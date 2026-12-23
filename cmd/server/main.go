// Command server is the MCP server. On Lambda (AWS_LAMBDA_RUNTIME_API set)
// it serves Function URL events; otherwise it listens on --listen for local
// development (`make dev`).
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms"
	"github.com/aws/aws-sdk-go-v2/service/pinpointsmsvoicev2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/ssm"

	"github.com/gesparza8138/aws-messaging-mcp/internal/awsclients"
	"github.com/gesparza8138/aws-messaging-mcp/internal/browsergate"
	"github.com/gesparza8138/aws-messaging-mcp/internal/guardrails"

	"github.com/gesparza8138/aws-messaging-mcp/internal/auth"
	"github.com/gesparza8138/aws-messaging-mcp/internal/httpapi"
	"github.com/gesparza8138/aws-messaging-mcp/internal/lambdaadapter"
	"github.com/gesparza8138/aws-messaging-mcp/internal/mcpserver"
	"github.com/gesparza8138/aws-messaging-mcp/internal/settings"
	"github.com/gesparza8138/aws-messaging-mcp/internal/signing"
)

func main() {
	listen := flag.String("listen", ":8000", "local listen address (ignored on Lambda)")
	flag.Parse()

	ctx := context.Background()
	s, err := settings.ResolveOriginSecret(ctx, settings.FromEnv(os.LookupEnv), os.LookupEnv, fetchParameter)
	if err != nil {
		log.Fatalf("settings: %v", err)
	}
	awsCfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(s.AWSRegion))
	if err != nil {
		log.Fatalf("aws config: %v", err)
	}
	verifier := auth.NewVerifier(s.CognitoIssuer, s.AllowedClientIDs, auth.NewJWKSProvider(s.JWKSURL()))

	// The browser function runs this same binary with only the gateway in it,
	// so slow browser calls cannot use up the messaging function's capacity.
	if prefix := os.Getenv("BROWSER_SECRET_PATH"); prefix != "" {
		gateway, err := newBrowserGateway(ctx, awsCfg, prefix)
		if err != nil {
			log.Fatalf("browser gateway: %v", err)
		}
		handler := httpapi.NewHandler(httpapi.Config{Settings: s, Verifier: verifier, Browser: gateway})
		lambda.Start((&lambdaadapter.Mux{HTTP: lambdaadapter.New(handler)}).Invoke)
		return
	}

	deps := mcpserver.Deps{
		Settings: s,
		SES:      sesv2.NewFromConfig(awsCfg),
	}
	// SMS/MMS tools register only once the stage is configured for them
	// (origination number allocated and wired via the eum stack).
	if s.OriginationIdentity != "" {
		deps.EUM = pinpointsmsvoicev2.NewFromConfig(awsCfg)
		deps.Media = s3.NewFromConfig(awsCfg)
		deps.EventLog = cloudwatchlogs.NewFromConfig(awsCfg)
	}
	// Files tools register once the bucket and signing key are wired (M4b).
	if s.FilesBucket != "" && s.FilesKeyPairID != "" {
		pemData, err := fetchParameter(ctx, os.Getenv("FILES_SIGNING_KEY_PARAM"))
		if err != nil {
			log.Fatalf("files signing key parameter: %v", err)
		}
		key, err := signing.ParsePrivateKeyPEM([]byte(pemData))
		if err != nil {
			log.Fatalf("files signing key: %v", err)
		}
		s3Client := s3.NewFromConfig(awsCfg)
		deps.Files = s3Client
		deps.Presign = s3.NewPresignClient(s3Client)
		deps.Metrics = cloudwatch.NewFromConfig(awsCfg)
		deps.Signer = &signing.Signer{KeyPairID: s.FilesKeyPairID, PrivateKey: key}
	}
	if s.RateLimitTable != "" {
		deps.Limiter = &guardrails.Limiter{
			Store:   &awsclients.DynamoCounters{Client: dynamodb.NewFromConfig(awsCfg), Table: s.RateLimitTable},
			PerHour: s.RateLimitPerHour,
			PerDay:  s.RateLimitPerDay,
		}
	}
	handler := httpapi.NewHandler(httpapi.Config{
		Settings: s,
		Verifier: verifier,
		MCP:      mcpserver.NewHandler(deps),
	})

	if os.Getenv("AWS_LAMBDA_RUNTIME_API") != "" {
		tasks := map[string]lambdaadapter.TaskFunc{}
		if deps.Files != nil {
			tasks["files-cleanup"] = deps.CleanupFiles
		}
		lambda.Start((&lambdaadapter.Mux{
			HTTP:  lambdaadapter.New(handler),
			Tasks: tasks,
		}).Invoke)
		return
	}
	log.Printf("listening on %s (stage %s)", *listen, s.Stage)
	srv := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

// newBrowserGateway reads how to start the Playwright MicroVM and the token
// its server expects, both written by the playwright-mcp-local deploy.
func newBrowserGateway(ctx context.Context, cfg aws.Config, prefix string) (*browsergate.Gateway, error) {
	raw, err := fetchParameter(ctx, prefix+"/gateway")
	if err != nil {
		return nil, err
	}
	launch, err := browsergate.ParseLaunch(raw)
	if err != nil {
		return nil, err
	}
	token, err := fetchParameter(ctx, prefix+"/token")
	if err != nil {
		return nil, err
	}
	return &browsergate.Gateway{API: lambdamicrovms.NewFromConfig(cfg), Launch: launch, Token: token}, nil
}

// fetchParameter reads a decrypted SSM parameter (cold start only).
func fetchParameter(ctx context.Context, name string) (string, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return "", err
	}
	out, err := ssm.NewFromConfig(cfg).GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(name),
		WithDecryption: aws.Bool(true),
	})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.Parameter.Value), nil
}
