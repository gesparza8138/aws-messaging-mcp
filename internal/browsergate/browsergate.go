// Package browsergate forwards MCP requests to the Playwright server that runs
// in a Lambda MicroVM (repo playwright-mcp-local), starting or waking the
// MicroVM when an agent connects. It keeps no state: the MCP session lives in
// the MicroVM, and the session id an agent holds names that MicroVM too.
package browsergate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms/types"

	"github.com/gesparza8138/aws-messaging-mcp/internal/httpapi"
	"github.com/gesparza8138/aws-messaging-mcp/internal/settings"
)

const (
	serverPort   = 8080
	passMinutes  = 30
	passReuse    = 25 * time.Minute
	recheckAfter = time.Minute
	maxBodyBytes = 6 << 20 // the Function URL limit
)

// API is the slice of the Lambda MicroVMs client the gateway needs.
type API interface {
	ListMicrovms(context.Context, *lambdamicrovms.ListMicrovmsInput, ...func(*lambdamicrovms.Options)) (*lambdamicrovms.ListMicrovmsOutput, error)
	GetMicrovm(context.Context, *lambdamicrovms.GetMicrovmInput, ...func(*lambdamicrovms.Options)) (*lambdamicrovms.GetMicrovmOutput, error)
	RunMicrovm(context.Context, *lambdamicrovms.RunMicrovmInput, ...func(*lambdamicrovms.Options)) (*lambdamicrovms.RunMicrovmOutput, error)
	CreateMicrovmAuthToken(context.Context, *lambdamicrovms.CreateMicrovmAuthTokenInput, ...func(*lambdamicrovms.Options)) (*lambdamicrovms.CreateMicrovmAuthTokenOutput, error)
}

// Launch says how to start a MicroVM. The Playwright stack writes it to
// Parameter Store, so that stack stays the only owner of these values. It
// names secrets but never contains them.
type Launch struct {
	ImageArn         string          `json:"imageArn"`
	ExecutionRoleArn string          `json:"executionRoleArn"`
	LogGroup         string          `json:"logGroup"`
	Region           string          `json:"region"`
	IdleSeconds      int32           `json:"idleSeconds"`
	SuspendedSeconds int32           `json:"suspendedSeconds"`
	MaximumSeconds   int32           `json:"maximumSeconds"`
	RunPayload       json.RawMessage `json:"runPayload"`
}

// ParseLaunch reads and checks the parameter.
func ParseLaunch(raw string) (Launch, error) {
	var l Launch
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		return Launch{}, fmt.Errorf("browser launch settings: %w", err)
	}
	if l.ImageArn == "" || l.ExecutionRoleArn == "" || l.LogGroup == "" || l.Region == "" ||
		l.IdleSeconds <= 0 || l.SuspendedSeconds <= 0 || l.MaximumSeconds <= 0 || len(l.RunPayload) == 0 {
		return Launch{}, errors.New("browser launch settings are incomplete")
	}
	return l, nil
}

// Gateway is the http.Handler mounted at /browser/mcp.
type Gateway struct {
	API    API
	Launch Launch
	// Token is the Playwright server's own bearer token.
	Token string
	// Client sends requests to the MicroVM; nil means http.DefaultClient.
	Client *http.Client
	// Now and Poll exist for tests; zero values mean the wall clock and 250 ms.
	Now  func() time.Time
	Poll time.Duration
	// Scheme is https unless a test sets it.
	Scheme string

	mu      sync.Mutex
	targets map[string]target
}

// More than one MicroVM can be up, because a spare is kept ready. An agent has
// to stay on the one that holds its session, so its id says which: the
// MicroVM's id, this separator, then the id the server gave.
const sessionSeparator = "~"

type target struct {
	id, host  string
	checkedAt time.Time
	pass      string
	passUntil time.Time
}

func (g *Gateway) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	// Without the monotonic reading: Lambda freezes the process between calls.
	return time.Now().Round(0)
}

// ServeHTTP implements http.Handler.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, _ := httpapi.PrincipalFrom(r.Context())
	if !p.HasScope(settings.ScopeBrowser) {
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+settings.ScopeBrowser+`"`)
		rpcError(w, http.StatusForbidden, "caller lacks required scope '"+settings.ScopeBrowser+"'")
		return
	}
	// A browser page must not reach this server; MCP clients send no Origin.
	if r.Header.Get("Origin") != "" {
		rpcError(w, http.StatusForbidden, "browser requests are not allowed")
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		// The server never sends messages on its own, and answering here keeps
		// a client's listening request from waking the MicroVM.
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes {
		rpcError(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	started := g.now()
	session := r.Header.Get("Mcp-Session-Id")
	id, inner, _ := strings.Cut(session, sessionSeparator)
	var t target
	state := "session"
	if session == "" {
		t, state, err = g.forNewSession(r.Context())
	} else {
		t, err = g.reach(r.Context(), id)
	}
	if err != nil && session != "" && (errors.Is(err, errEnded) || inner == "") {
		// Per the MCP spec a 404 makes the client connect again.
		rpcError(w, http.StatusNotFound, "Session not found")
		return
	}
	if err != nil {
		log.Printf("browser: microvm unavailable: %v", err)
		rpcError(w, http.StatusServiceUnavailable, "The browser could not start. Try again in a minute.")
		return
	}
	ready := g.now()
	status, err := g.forward(w, r, body, t, inner)
	if err != nil {
		g.forget(t.id)
		log.Printf("browser: forward failed: %v", err)
		rpcError(w, http.StatusBadGateway, "The browser did not answer. Try again.")
		return
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden || status >= 500 {
		g.forget(t.id)
	}
	// #nosec G706 -- state is a fixed word or an AWS state name, never caller text
	log.Printf("browser: from=%s status=%d acquire_ms=%d answer_ms=%d",
		state, status, ready.Sub(started).Milliseconds(), g.now().Sub(ready).Milliseconds())
}

func (g *Gateway) forget(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.targets, id)
}

var errEnded = errors.New("the microvm has ended")

// forNewSession finds the best MicroVM, or starts one. The string says which,
// for the log.
func (g *Gateway) forNewSession(ctx context.Context) (target, string, error) {
	id, state, err := g.best(ctx)
	if err != nil {
		return target{}, "", err
	}
	if id == "" {
		state = "NEW"
		if id, err = g.run(ctx); err != nil {
			return target{}, "", err
		}
	}
	t, err := g.reach(ctx, id)
	return t, strings.ToLower(string(state)), err
}

// reach returns the address of a MicroVM and a pass for it, waiting while it
// is still starting.
func (g *Gateway) reach(ctx context.Context, id string) (target, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	known := g.targets[id]
	hasPass := g.now().Before(known.passUntil)
	if hasPass && g.now().Sub(known.checkedAt) < recheckAfter {
		return known, nil
	}
	host, err := g.waitUntilUp(ctx, id)
	if err != nil {
		return target{}, err
	}
	t := target{id: id, host: host, checkedAt: g.now(), pass: known.pass, passUntil: known.passUntil}
	if !hasPass {
		out, err := g.API.CreateMicrovmAuthToken(ctx, &lambdamicrovms.CreateMicrovmAuthTokenInput{
			MicrovmIdentifier:   aws.String(id),
			ExpirationInMinutes: aws.Int32(passMinutes),
			AllowedPorts:        []types.PortSpecification{&types.PortSpecificationMemberPort{Value: serverPort}},
		})
		if err != nil {
			return target{}, fmt.Errorf("create pass: %w", err)
		}
		t.pass, t.passUntil = out.AuthToken["X-aws-proxy-auth"], g.now().Add(passReuse)
	}
	if g.targets == nil {
		g.targets = map[string]target{}
	}
	g.targets[id] = t
	return t, nil
}

func live(s types.MicrovmState) bool {
	switch s {
	case types.MicrovmStatePending, types.MicrovmStateRunning, types.MicrovmStateSuspending, types.MicrovmStateSuspended:
		return true
	}
	return false
}

// best picks the MicroVM for a new session as playwright-mcp-local does: the
// newest image version, then the one with the most time left. Ended ones stay
// listed for a while, so every page is read.
func (g *Gateway) best(ctx context.Context) (string, types.MicrovmState, error) {
	var top types.MicrovmItem
	var topVersion int
	var next *string
	for {
		out, err := g.API.ListMicrovms(ctx, &lambdamicrovms.ListMicrovmsInput{ImageIdentifier: aws.String(g.Launch.ImageArn), NextToken: next})
		if err != nil {
			return "", "", fmt.Errorf("list: %w", err)
		}
		for _, m := range out.Items {
			if !live(m.State) {
				continue
			}
			version, _ := strconv.Atoi(aws.ToString(m.ImageVersion))
			newer := version > topVersion || version == topVersion && aws.ToTime(m.StartedAt).After(aws.ToTime(top.StartedAt))
			if top.MicrovmId == nil || newer {
				top, topVersion = m, version
			}
		}
		if next = out.NextToken; next == nil {
			return aws.ToString(top.MicrovmId), top.State, nil
		}
	}
}

func (g *Gateway) run(ctx context.Context) (string, error) {
	connector := func(name string) []string {
		return []string{"arn:aws:lambda:" + g.Launch.Region + ":aws:network-connector:aws-network-connector:" + name}
	}
	out, err := g.API.RunMicrovm(ctx, &lambdamicrovms.RunMicrovmInput{
		ImageIdentifier:  aws.String(g.Launch.ImageArn),
		ExecutionRoleArn: aws.String(g.Launch.ExecutionRoleArn),
		// Agents that connect in the same minute share one MicroVM.
		ClientToken:              aws.String(fmt.Sprintf("browsergate-%d", g.now().Unix()/60)),
		Logging:                  &types.LoggingMemberCloudWatch{Value: types.CloudWatchLogging{LogGroup: aws.String(g.Launch.LogGroup)}},
		IngressNetworkConnectors: connector("HTTP_INGRESS"),
		EgressNetworkConnectors:  connector("INTERNET_EGRESS"),
		IdlePolicy: &types.IdlePolicy{
			AutoResumeEnabled:        aws.Bool(true),
			MaxIdleDurationSeconds:   aws.Int32(g.Launch.IdleSeconds),
			SuspendedDurationSeconds: aws.Int32(g.Launch.SuspendedSeconds),
		},
		MaximumDurationInSeconds: aws.Int32(g.Launch.MaximumSeconds),
		RunHookPayload:           aws.String(string(g.Launch.RunPayload)),
	})
	if err != nil {
		return "", fmt.Errorf("run: %w", err)
	}
	return aws.ToString(out.MicrovmId), nil
}

func (g *Gateway) waitUntilUp(ctx context.Context, id string) (string, error) {
	poll := g.Poll
	if poll == 0 {
		poll = 250 * time.Millisecond
	}
	for {
		m, err := g.API.GetMicrovm(ctx, &lambdamicrovms.GetMicrovmInput{MicrovmIdentifier: aws.String(id)})
		var missing *types.ResourceNotFoundException
		if errors.As(err, &missing) {
			return "", errEnded
		}
		if err != nil {
			return "", fmt.Errorf("get: %w", err)
		}
		// A suspended one wakes up by itself when the request reaches it.
		if m.State == types.MicrovmStateRunning || m.State == types.MicrovmStateSuspended {
			return strings.TrimSuffix(strings.TrimPrefix(aws.ToString(m.Endpoint), "https://"), "/"), nil
		}
		if !live(m.State) {
			return "", fmt.Errorf("%w: %s %s", errEnded, m.State, aws.ToString(m.StateReason))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(poll):
		}
	}
}

// Only these cross the gateway. The caller's own token and the origin secret
// must not reach the MicroVM.
var (
	requestHeaders  = []string{"Accept", "Content-Type", "Mcp-Protocol-Version", "Last-Event-Id"}
	responseHeaders = []string{"Content-Type", "Allow"}
)

func (g *Gateway) forward(w http.ResponseWriter, r *http.Request, body []byte, t target, session string) (int, error) {
	scheme := g.Scheme
	if scheme == "" {
		scheme = "https"
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, scheme+"://"+t.host+"/mcp", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	for _, h := range requestHeaders {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	req.Header.Set("Authorization", "Bearer "+g.Token)
	req.Header.Set("X-Aws-Proxy-Auth", t.pass)
	req.Header.Set("X-Aws-Proxy-Port", fmt.Sprint(serverPort))
	client := g.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req) // #nosec G704 -- the host is AWS's answer for a MicroVM of our image; IAM refuses others
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	// Read it all first, so a connection that breaks halfway is an error and
	// not a cut-off answer.
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	for _, h := range responseHeaders {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if v := resp.Header.Get("Mcp-Session-Id"); v != "" {
		w.Header().Set("Mcp-Session-Id", t.id+sessionSeparator+v)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
	return resp.StatusCode, nil
}

func rpcError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"error":   map[string]any{"code": -32000, "message": message},
		"id":      nil,
	})
}
