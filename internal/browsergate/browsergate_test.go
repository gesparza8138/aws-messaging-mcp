package browsergate

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms/types"

	"github.com/gesparza8138/aws-messaging-mcp/internal/auth"
	"github.com/gesparza8138/aws-messaging-mcp/internal/httpapi"
	"github.com/gesparza8138/aws-messaging-mcp/internal/settings"
)

const launchJSON = `{"imageArn":"arn:img","executionRoleArn":"arn:role","logGroup":"/log","region":"us-west-2","idleSeconds":300,"suspendedSeconds":28800,"maximumSeconds":28800,"runPayload":{"exitNode":"exit"}}`

type fakeAPI struct {
	pages    [][]types.MicrovmItem
	states   []types.MicrovmState // successive GetMicrovm answers; the last repeats
	endpoint string
	gets     int
	lists    int
	passes   int
	runs     []*lambdamicrovms.RunMicrovmInput
	got      string
	listErr  error
	getErr   error
	runErr   error
	passErr  error
}

func (f *fakeAPI) ListMicrovms(_ context.Context, in *lambdamicrovms.ListMicrovmsInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.ListMicrovmsOutput, error) {
	f.lists++
	if f.listErr != nil {
		return nil, f.listErr
	}
	i := 0
	if in.NextToken != nil {
		i = 1
	}
	out := &lambdamicrovms.ListMicrovmsOutput{}
	if i < len(f.pages) {
		out.Items = f.pages[i]
	}
	if i+1 < len(f.pages) {
		out.NextToken = aws.String("more")
	}
	return out, nil
}

func (f *fakeAPI) GetMicrovm(_ context.Context, in *lambdamicrovms.GetMicrovmInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.GetMicrovmOutput, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	f.got = aws.ToString(in.MicrovmIdentifier)
	s := f.states[min(f.gets, len(f.states)-1)]
	f.gets++
	return &lambdamicrovms.GetMicrovmOutput{MicrovmId: in.MicrovmIdentifier, State: s, Endpoint: aws.String("https://" + f.endpoint + "/")}, nil
}

func (f *fakeAPI) RunMicrovm(_ context.Context, in *lambdamicrovms.RunMicrovmInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.RunMicrovmOutput, error) {
	if f.runErr != nil {
		return nil, f.runErr
	}
	f.runs = append(f.runs, in)
	return &lambdamicrovms.RunMicrovmOutput{MicrovmId: aws.String("fresh")}, nil
}

func (f *fakeAPI) CreateMicrovmAuthToken(context.Context, *lambdamicrovms.CreateMicrovmAuthTokenInput, ...func(*lambdamicrovms.Options)) (*lambdamicrovms.CreateMicrovmAuthTokenOutput, error) {
	f.passes++
	if f.passErr != nil {
		return nil, f.passErr
	}
	return &lambdamicrovms.CreateMicrovmAuthTokenOutput{AuthToken: map[string]string{"X-aws-proxy-auth": "aws-pass"}}, nil
}

func item(id string, state types.MicrovmState, minute int) types.MicrovmItem {
	return versioned(id, state, "3.0", minute)
}

func versioned(id string, state types.MicrovmState, version string, minute int) types.MicrovmItem {
	return types.MicrovmItem{ImageVersion: aws.String(version), MicrovmId: aws.String(id), State: state, StartedAt: aws.Time(time.Unix(int64(minute*60), 0))}
}

type rig struct {
	g     *Gateway
	api   *fakeAPI
	clock time.Time
	seen  []*http.Request
	body  string
}

// newRig puts a gateway in front of a fake Playwright server.
func newRig(t *testing.T, api *fakeAPI, status int) *rig {
	t.Helper()
	r := &rig{api: api, clock: time.Unix(6000, 0)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.body = string(b)
		r.seen = append(r.seen, req)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Mcp-Session-Id", "s1")
		w.Header().Set("X-Internal", "no")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "data: {}\n\n")
	}))
	t.Cleanup(srv.Close)
	api.endpoint = strings.TrimPrefix(srv.URL, "http://")
	launch, err := ParseLaunch(launchJSON)
	if err != nil {
		t.Fatal(err)
	}
	r.g = &Gateway{API: api, Launch: launch, Token: "server-token", Scheme: "http", Poll: time.Millisecond, Now: func() time.Time { return r.clock }}
	return r
}

func (r *rig) call(method string, headers map[string]string, scopes ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/browser/mcp", strings.NewReader(`{"x":1}`))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	set := map[string]struct{}{}
	for _, s := range scopes {
		set[s] = struct{}{}
	}
	req = req.WithContext(httpapi.WithPrincipal(req.Context(), auth.Principal{Subject: "u", Scopes: set}))
	rec := httptest.NewRecorder()
	r.g.ServeHTTP(rec, req)
	return rec
}

func (r *rig) post(headers map[string]string) *httptest.ResponseRecorder {
	return r.call(http.MethodPost, headers, settings.ScopeBrowser)
}

var running = []types.MicrovmState{types.MicrovmStateRunning}

func TestNewSessionGetsTheBestMicroVM(t *testing.T) {
	api := &fakeAPI{states: running, pages: [][]types.MicrovmItem{
		{versioned("ended", types.MicrovmStateTerminated, "9", 99), versioned("old-image", types.MicrovmStateRunning, "2", 50), versioned("older", types.MicrovmStateRunning, "10", 5)},
		{versioned("newest", types.MicrovmStateSuspended, "10", 9), versioned("middle", types.MicrovmStateRunning, "10", 7)},
	}}
	r := newRig(t, api, http.StatusOK)
	rec := r.post(map[string]string{"Authorization": "Bearer caller-token", "X-Origin-Secret": "origin", "Accept": "a/b"})
	if rec.Code != http.StatusOK || rec.Body.String() != "data: {}\n\n" || api.got != "newest" || len(api.runs) != 0 {
		t.Fatalf("got %d %q from %q, runs %d", rec.Code, rec.Body, api.got, len(api.runs))
	}
	if rec.Header().Get("Mcp-Session-Id") != "newest~s1" || rec.Header().Get("Content-Type") != "text/event-stream" || rec.Header().Get("X-Internal") != "" {
		t.Errorf("response headers: %v", rec.Header())
	}
	h := r.seen[0].Header
	if h.Get("Authorization") != "Bearer server-token" || h.Get("X-Origin-Secret") != "" || h.Get("X-Aws-Proxy-Auth") != "aws-pass" ||
		h.Get("X-Aws-Proxy-Port") != "8080" || h.Get("Accept") != "a/b" || h.Get("Mcp-Session-Id") != "" || r.body != `{"x":1}` {
		t.Errorf("forwarded %v %q", h, r.body)
	}
}

func TestSessionStaysOnItsMicroVM(t *testing.T) {
	api := &fakeAPI{states: running, pages: [][]types.MicrovmItem{{item("spare", types.MicrovmStateSuspended, 9)}}}
	r := newRig(t, api, http.StatusOK)
	rec := r.post(map[string]string{"Mcp-Session-Id": "mine~s1"})
	if rec.Code != http.StatusOK || api.got != "mine" || api.lists != 0 || r.seen[0].Header.Get("Mcp-Session-Id") != "s1" {
		t.Fatalf("got %d from %q, lists %d, session %q", rec.Code, api.got, api.lists, r.seen[0].Header.Get("Mcp-Session-Id"))
	}
}

func TestEndedSessionIsNotFound(t *testing.T) {
	for name, api := range map[string]*fakeAPI{
		"ended":     {states: []types.MicrovmState{types.MicrovmStateTerminated}},
		"forgotten": {getErr: &types.ResourceNotFoundException{}},
	} {
		if rec := newRig(t, api, http.StatusOK).post(map[string]string{"Mcp-Session-Id": "gone~s1"}); rec.Code != http.StatusNotFound || len(api.runs) != 0 {
			t.Errorf("%s: %d, runs %d", name, rec.Code, len(api.runs))
		}
	}
	// An id this gateway never gave out.
	api := &fakeAPI{getErr: errors.New("invalid id")}
	if rec := newRig(t, api, http.StatusOK).post(map[string]string{"Mcp-Session-Id": "nonsense"}); rec.Code != http.StatusNotFound {
		t.Errorf("nonsense: %d", rec.Code)
	}
}

func TestStartsOneAndWaits(t *testing.T) {
	api := &fakeAPI{states: []types.MicrovmState{types.MicrovmStatePending, types.MicrovmStatePending, types.MicrovmStateRunning}}
	r := newRig(t, api, http.StatusOK)
	if rec := r.post(nil); rec.Code != http.StatusOK || api.got != "fresh" || api.gets != 3 {
		t.Fatalf("got %d from %q after %d checks", rec.Code, api.got, api.gets)
	}
	in := api.runs[0]
	if aws.ToString(in.RunHookPayload) != `{"exitNode":"exit"}` || aws.ToInt32(in.IdlePolicy.MaxIdleDurationSeconds) != 300 ||
		aws.ToString(in.ClientToken) != "browsergate-100" || !strings.HasSuffix(in.EgressNetworkConnectors[0], ":INTERNET_EGRESS") {
		t.Errorf("run input: %+v", in)
	}
}

func TestReusesTargetThenRechecks(t *testing.T) {
	api := &fakeAPI{states: running}
	r := newRig(t, api, http.StatusOK)
	call := func(gets, passes int) {
		t.Helper()
		r.post(map[string]string{"Mcp-Session-Id": "a~s1"})
		if api.gets != gets || api.passes != passes {
			t.Fatalf("checks %d passes %d, want %d and %d", api.gets, api.passes, gets, passes)
		}
	}
	call(1, 1)
	call(1, 1)
	r.clock = r.clock.Add(2 * time.Minute)
	call(2, 1)
	r.clock = r.clock.Add(26 * time.Minute)
	call(3, 2)
}

func TestForgetsTargetAfterServerError(t *testing.T) {
	api := &fakeAPI{states: running}
	r := newRig(t, api, http.StatusBadGateway)
	for range 2 {
		if rec := r.post(map[string]string{"Mcp-Session-Id": "a~s1"}); rec.Code != http.StatusBadGateway {
			t.Fatalf("status %d", rec.Code)
		}
	}
	if api.gets != 2 {
		t.Fatalf("checks %d", api.gets)
	}
}

func TestRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		method  string
		headers map[string]string
		scope   string
		want    int
	}{
		"no scope":     {http.MethodPost, nil, "msg/read", http.StatusForbidden},
		"web page":     {http.MethodPost, map[string]string{"Origin": "https://evil.example"}, settings.ScopeBrowser, http.StatusForbidden},
		"listening":    {http.MethodGet, nil, settings.ScopeBrowser, http.StatusMethodNotAllowed},
		"other method": {http.MethodPut, nil, settings.ScopeBrowser, http.StatusMethodNotAllowed},
	} {
		api := &fakeAPI{states: running}
		r := newRig(t, api, http.StatusOK)
		if rec := r.call(c.method, c.headers, c.scope); rec.Code != c.want || api.lists != 0 {
			t.Errorf("%s: %d, lists %d", name, rec.Code, api.lists)
		}
	}
}

func TestTooLarge(t *testing.T) {
	r := newRig(t, &fakeAPI{states: running}, http.StatusOK)
	req := httptest.NewRequest(http.MethodPost, "/browser/mcp", strings.NewReader(strings.Repeat("x", maxBodyBytes+1)))
	req = req.WithContext(httpapi.WithPrincipal(req.Context(), auth.Principal{Scopes: map[string]struct{}{settings.ScopeBrowser: {}}}))
	rec := httptest.NewRecorder()
	r.g.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestStartFailuresHideDetails(t *testing.T) {
	boom := errors.New("arn:aws:secret-detail")
	one := [][]types.MicrovmItem{{item("a", types.MicrovmStateRunning, 1)}}
	for name, api := range map[string]*fakeAPI{
		"list": {listErr: boom},
		"run":  {runErr: boom},
		"get":  {getErr: boom, pages: one},
		"pass": {passErr: boom, pages: one, states: running},
		"dies": {states: []types.MicrovmState{types.MicrovmStateTerminated}},
	} {
		rec := newRig(t, api, http.StatusOK).post(nil)
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "secret-detail") {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}

func TestWaitStopsWithTheRequest(t *testing.T) {
	r := newRig(t, &fakeAPI{states: []types.MicrovmState{types.MicrovmStatePending}}, http.StatusOK)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.g.waitUntilUp(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
}

func TestUnreachable(t *testing.T) {
	api := &fakeAPI{states: running, pages: [][]types.MicrovmItem{{item("a", types.MicrovmStateRunning, 1)}}}
	r := newRig(t, api, http.StatusOK)
	api.endpoint = "127.0.0.1:1"
	if rec := r.post(nil); rec.Code != http.StatusBadGateway || len(r.g.targets) != 0 {
		t.Fatalf("status %d, targets %v", rec.Code, r.g.targets)
	}
	api.endpoint = "bad host"
	if rec := r.post(nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestDefaultClock(t *testing.T) {
	if d := time.Since((&Gateway{}).now()); d < 0 || d > time.Minute {
		t.Fatalf("clock off by %v", d)
	}
}

func TestParseLaunch(t *testing.T) {
	for _, bad := range []string{"", "{}", strings.Replace(launchJSON, "arn:role", "", 1), strings.Replace(launchJSON, "300", "0", 1)} {
		if _, err := ParseLaunch(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
