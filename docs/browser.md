# Browser endpoint

`https://dev.mcp.gabriel-esparza.com/browser/mcp` gives agents the Playwright
MCP server from the private `playwright-mcp-local` repo, which runs in a Lambda
MicroVM. It uses the same sign-in and IP allow-list as the messaging endpoint.
It exists only on stages that set `BrowserName`; today that is dev.

```mermaid
flowchart LR
  A[Agent] --> CF[CloudFront]
  CF -->|/mcp| M[Messaging function]
  CF -->|/browser/*| B[Browser function]
  B -->|starts, finds| V[MicroVM: Playwright]
  B -->|requests| V
```

## How it works

- Connecting is what wakes the browser. The function picks the MicroVM with the
  newest image and the most time left, or starts one, and waits until it is up.
  A paused one wakes by itself when the request arrives.
- The session id an agent gets is `<MicroVM id>~<server's id>`, so its later
  requests reach the MicroVM that holds its session, and the function keeps no
  state.
- When that MicroVM has ended, the agent gets a 404 and connects again, as the
  MCP specification says. A MicroVM lives for 8 hours at most.
- Only the MCP headers are passed on. The caller's token and the origin secret
  stay in the function, which adds the Playwright server's own token.

## Why a separate function

It is the same binary with only `internal/browsergate` active. Browser calls can
take a minute, and would use up the messaging function's reserved concurrency.
It also has MicroVM permissions that the messaging role should not have. It
cannot read the key that encrypts saved logins.

## Settings

| Where | Name | What |
| --- | --- | --- |
| `infra/params/<stage>.json` | `BrowserName` | The Playwright stack and image, such as `playwright-mcp-dev`. Empty leaves the browser out |
| `infra/params/<stage>.json` | `BrowserSecretPath` | Parameter Store path of that stack, such as `/playwright-mcp/dev` |
| Parameter Store, under that path | `gateway` | How to start a MicroVM. Written by the Playwright stack, so deploy that one first |
| Parameter Store, under that path | `token` | The Playwright server's token |

The function reads both parameters when it starts, so after changing one,
redeploy or wait for new function instances.

## Limits

- A call that takes longer than 115 seconds fails.
- An answer can be up to 6 MB, the limit of a Function URL.
- The scope is `msg/browser:use`. Only the browser endpoint asks for it, so
  messaging connections keep the scopes they have.

## Checking it

The e2e suite skips the browser unless asked. With the environment from
[testing.md](testing.md):

```bash
E2E_BROWSER=1 go test -tags e2e -count=1 -run TestBrowser -v ./e2e/
```

The function logs one line for each request: which kind of MicroVM it found
(`running`, `suspended`, `new` or `session`), the status, and the time spent
finding it and getting the answer.
