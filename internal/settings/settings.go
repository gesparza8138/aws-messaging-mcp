// Package settings resolves the server configuration from environment
// variables so the same binary runs unchanged on Lambda (variables set by
// CloudFormation) and locally (variables set by the shell or `make dev`).
package settings

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// ScopesSupported lists the resource-server scopes (PRD A6) in the order
// advertised in the protected-resource metadata.
var ScopesSupported = []string{
	"msg/read",
	"msg/email:send",
	"msg/sms:send",
	"msg/files:write",
}

// ScopeBrowser lets a caller use the browser at /browser/mcp. It is advertised
// only there, so messaging clients neither ask for it nor hold it.
const ScopeBrowser = "msg/browser:use"

const (
	defaultStage       = "dev"
	defaultRegion      = "us-west-2"
	defaultResourceURL = "http://127.0.0.1:8000/mcp/"
)

// Settings is the immutable server configuration.
type Settings struct {
	// Stage is the deployment stage, dev or prod.
	Stage string
	// AWSRegion is the region the server operates in.
	AWSRegion string
	// MCPResourceURL is the canonical RFC 9728 resource identifier.
	MCPResourceURL string
	// BrowserResourceURL is the RFC 9728 identifier of the browser endpoint;
	// empty on stages without one.
	BrowserResourceURL string
	// PublicBaseURL is the origin clients reach the server on.
	PublicBaseURL string
	// CognitoIssuer is the user-pool issuer URL (the JWT iss claim).
	CognitoIssuer string
	// CognitoDomain is the hosted-UI base URL (authorize/token endpoints).
	CognitoDomain string
	// AllowedClientIDs are the app-client ids accepted in the client_id claim.
	AllowedClientIDs []string
	// AuthMetadataMode is "direct" (advertise Cognito) or "fronted"
	// (advertise this host, whose RFC 8414 document adds
	// code_challenge_methods_supported - PRD R2).
	AuthMetadataMode string
	// RequireOriginSecret enforces the CloudFront origin-secret header.
	RequireOriginSecret bool
	// OriginSecret is the expected X-Origin-Secret value; empty means unset.
	OriginSecret string
	// BreakGlassEnabled activates the static bearer fallback (PRD A7).
	BreakGlassEnabled bool
	// BreakGlassSHA256 is the hex digest of the break-glass token.
	BreakGlassSHA256 string
	// BreakGlassScopes are granted to a break-glass caller.
	BreakGlassScopes []string
	// SESConfigurationSet is injected into every send (never caller-set).
	SESConfigurationSet string
	// SESReplyTo is the default Reply-To when the caller omits one.
	SESReplyTo string
	// OptInPhoneNumber is the public toll-free number shown on /opt-in
	// (E.164; empty until the eum stack exists — the page falls back to a
	// generic phrase). Kept out of the repo, injected from SSM.
	OptInPhoneNumber string
	// SESSenderAddresses is the sender allow-list (PRD §8).
	SESSenderAddresses []string
	// RecipientAllowList restricts recipients when non-empty ("test mode").
	RecipientAllowList []string
	// MaxRecipients caps recipients per email.
	MaxRecipients int
	// RateLimitPerHour / RateLimitPerDay bound sends per tool (0 = off).
	RateLimitPerHour int
	RateLimitPerDay  int
	// EmailMaxRawBytes caps the decoded size of Content.Raw.
	EmailMaxRawBytes int
	// RateLimitTable is the DynamoDB counters table name.
	RateLimitTable string
	// EUMConfigurationSet is injected into every SMS/MMS send.
	EUMConfigurationSet string
	// OriginationIdentity is the server's toll-free number (E.164); the only
	// origination the tools accept (PRD S1). It is what a caller names and what
	// the opt-in page shows, but it is not what the send is authorized against
	// - see OriginationIdentityARN.
	OriginationIdentity string
	// OriginationIdentityARN is the same number as an ARN, sent to the API when
	// set. An E.164 string does not resolve to the phone-number resource during
	// authorization, so a least-privilege policy scoped to that ARN (PRD S1)
	// never matches and every send is denied for the action rather than for the
	// resource. Empty falls back to OriginationIdentity for stages with no
	// number configured.
	OriginationIdentityARN string
	// ProtectConfigurationID is injected into every SMS/MMS send.
	ProtectConfigurationID string
	// SMSMaxPrice is the per-message USD ceiling (PRD §8).
	SMSMaxPrice string
	// MediaBucket holds MMS media; MediaUrls must point inside it.
	MediaBucket string
	// EUMEventsLogGroup is the stage's EUM event trail, read by
	// sms_get_message_status.
	EUMEventsLogGroup string
	// MediaMaxBytes caps the decoded size of an inline MediaUpload.
	MediaMaxBytes int
	// FilesBucket is the shared-downloads bucket behind CloudFront (M4b).
	FilesBucket string
	// FilesKeyPairID is the CloudFront public-key id trusted for /files/*.
	FilesKeyPairID string
	// FilesMaxExpiryDays bounds signed-link lifetimes (PRD §5.3).
	FilesMaxExpiryDays int
	// FilesMaxBodyBytes caps inline files_put_object bodies.
	FilesMaxBodyBytes int64
	// FilesMaxUploadBytes caps presigned uploads.
	FilesMaxUploadBytes int64
	// FilesQuotaBytes is the total-bucket backstop (0 disables).
	FilesQuotaBytes int64
	// AllowRiskyContentTypes bypasses the content-type deny-list (dev only).
	AllowRiskyContentTypes bool
}

// JWKSURL returns the Cognito JWKS endpoint for the configured issuer.
func (s Settings) JWKSURL() string {
	return s.CognitoIssuer + "/.well-known/jwks.json"
}

// Lookup reads one variable; it matches the signature of os.LookupEnv.
type Lookup func(key string) (string, bool)

// FromEnv builds Settings from environment variables via lookup.
func FromEnv(lookup Lookup) Settings {
	get := func(key, fallback string) string {
		if v, ok := lookup(key); ok && v != "" {
			return v
		}
		return fallback
	}
	resourceURL := get("MCP_RESOURCE_URL", defaultResourceURL)
	return Settings{
		Stage:                  get("STAGE", defaultStage),
		AWSRegion:              get("AWS_REGION", defaultRegion),
		MCPResourceURL:         resourceURL,
		PublicBaseURL:          get("PUBLIC_BASE_URL", baseOf(resourceURL)),
		BrowserResourceURL:     get("BROWSER_RESOURCE_URL", ""),
		CognitoIssuer:          get("COGNITO_ISSUER", ""),
		CognitoDomain:          get("COGNITO_DOMAIN", ""),
		AllowedClientIDs:       splitCSV(get("ALLOWED_CLIENT_IDS", "")),
		AuthMetadataMode:       get("AUTH_METADATA_MODE", "direct"),
		RequireOriginSecret:    strings.EqualFold(get("REQUIRE_ORIGIN_SECRET", "false"), "true"),
		OriginSecret:           get("ORIGIN_SECRET", ""),
		BreakGlassEnabled:      strings.EqualFold(get("BREAK_GLASS_ENABLED", "false"), "true"),
		BreakGlassSHA256:       get("BREAK_GLASS_SHA256", ""),
		BreakGlassScopes:       splitCSV(get("BREAK_GLASS_SCOPES", "msg/read")),
		SESConfigurationSet:    get("SES_CONFIGURATION_SET", ""),
		SESReplyTo:             get("SES_REPLY_TO", ""),
		OptInPhoneNumber:       get("OPT_IN_PHONE_NUMBER", ""),
		SESSenderAddresses:     splitCSV(get("SES_SENDER_ADDRESSES", "")),
		RecipientAllowList:     splitCSV(get("RECIPIENT_ALLOW_LIST", "")),
		MaxRecipients:          intOr(get("MAX_RECIPIENTS", ""), 10),
		RateLimitPerHour:       intOr(get("RATE_LIMIT_PER_HOUR", ""), 20),
		RateLimitPerDay:        intOr(get("RATE_LIMIT_PER_DAY", ""), 300),
		EmailMaxRawBytes:       intOr(get("EMAIL_MAX_RAW_BYTES", ""), 10*1024*1024),
		EUMConfigurationSet:    get("EUM_CONFIGURATION_SET", ""),
		OriginationIdentity:    get("ORIGINATION_IDENTITY", ""),
		OriginationIdentityARN: get("ORIGINATION_IDENTITY_ARN", ""),
		ProtectConfigurationID: get("PROTECT_CONFIGURATION_ID", ""),
		SMSMaxPrice:            get("SMS_MAX_PRICE", "0.05"),
		MediaBucket:            get("MEDIA_BUCKET", ""),
		EUMEventsLogGroup:      get("EUM_EVENTS_LOG_GROUP", ""),
		MediaMaxBytes:          intOr(get("MEDIA_MAX_BYTES", ""), 5*1024*1024),
		FilesBucket:            get("FILES_BUCKET", ""),
		FilesKeyPairID:         get("FILES_KEY_PAIR_ID", ""),
		FilesMaxExpiryDays:     intOr(get("FILES_MAX_EXPIRY_DAYS", ""), 365),
		FilesMaxBodyBytes:      int64(intOr(get("FILES_MAX_BODY_BYTES", ""), 4*1024*1024)),
		FilesMaxUploadBytes:    int64(intOr(get("FILES_MAX_UPLOAD_BYTES", ""), 500*1024*1024)),
		FilesQuotaBytes:        int64(intOr(get("FILES_QUOTA_BYTES", ""), 0)),
		AllowRiskyContentTypes: strings.EqualFold(get("ALLOW_RISKY_CONTENT_TYPES", "false"), "true"),
		RateLimitTable:         get("RATE_LIMIT_TABLE", ""),
	}
}

func intOr(value string, fallback int) int {
	if value == "" {
		return fallback
	}
	n := 0
	for _, c := range value {
		if c < '0' || c > '9' {
			return fallback
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// ParameterFetcher fetches a decrypted SSM parameter by name.
type ParameterFetcher func(ctx context.Context, name string) (string, error)

// ResolveOriginSecret fills OriginSecret from the SSM parameter named by
// ORIGIN_SECRET_PARAM when no literal secret is set (cold-start resolution,
// PRD S1/S2). A missing parameter name leaves the settings unchanged.
func ResolveOriginSecret(ctx context.Context, s Settings, lookup Lookup, fetch ParameterFetcher) (Settings, error) {
	name, _ := lookup("ORIGIN_SECRET_PARAM")
	if s.OriginSecret != "" || name == "" {
		return s, nil
	}
	value, err := fetch(ctx, name)
	if err != nil {
		return s, fmt.Errorf("resolve origin secret %q: %w", name, err)
	}
	s.OriginSecret = value
	return s, nil
}

func baseOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return rawURL
	}
	return u.Scheme + "://" + u.Host
}

func splitCSV(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// SendingIdentity is the value the EUM API is called with: the ARN when one is
// configured, so authorization resolves the phone-number resource a scoped
// policy names, otherwise the E.164 number.
func (s Settings) SendingIdentity() string {
	if s.OriginationIdentityARN != "" {
		return s.OriginationIdentityARN
	}
	return s.OriginationIdentity
}
