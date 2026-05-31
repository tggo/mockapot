# Proxy mode: mock any host without changing the service's config

Normally a service has to be pointed at mockapot: its base URL becomes
`http://localhost:8080`. Some clients make that hard (a base URL that is not
configurable, several APIs at once, an SDK that insists on `https://`). In
proxy mode the service keeps its real URLs and only gets two environment
variables:

1. `HTTPS_PROXY` (and `HTTP_PROXY`) pointing at mockapot;
2. a variable that makes it trust mockapot's local CA.

```sh
mockapot -dir mocks -proxy
# first start makes mocks/ca/ca.pem (certificate) and mocks/ca/ca-key.pem (key, 0600)
```

## How it works

The client sends `CONNECT api.stripe.com:443`. mockapot answers 200, finishes
TLS itself with a certificate for `api.stripe.com` signed by its CA, and
answers the requests inside the tunnel like any other: stub, state, git, rec,
spec, llm, miss. Plain `http://` URLs through the proxy need no certificate.

A stub can be pinned to one host, so one mocks dir serves several APIs:

```json
{
  "request": {"method": "GET", "host": "api.stripe.com", "urlPath": "/v1/charges"},
  "response": {"status": 200, "jsonBody": {"object": "list", "data": []}}
}
```

A stub without `host` matches every host. The journal and the dashboard show
the host of each request. A miss lists `host: want …, got …` among the reasons.

`-proxy -record proxy` records instead: an unknown request goes to the host it
was meant for and is saved as a stub pinned to that host.

Through the proxy, `/__admin/` paths belong to the real host: the admin API
answers only on mockapot's own address.

## Trusting the CA

The CA is made per install and never leaves your machine. Do not commit it, and
do not use a CA someone else published: whoever holds its key can read the
traffic of everyone who trusts it. `mocks/ca/` has its own `.gitignore` for that
reason.

Get the certificate from the file or from the running instance:

```sh
curl -s localhost:8080/__admin/ca.pem -o mockapot-ca.pem
```

Then, per runtime (only for the process under test, never system-wide):

| Runtime | How |
|---|---|
| curl | `curl -x http://localhost:8080 --cacert mocks/ca/ca.pem https://api.stripe.com/v1/charges` |
| Go | Linux: `SSL_CERT_FILE=mocks/ca/ca.pem HTTPS_PROXY=http://localhost:8080 go run .` (replaces the system roots for this process, so only mocked hosts work). macOS: Go uses the system verifier and ignores `SSL_CERT_FILE`, so add the PEM to `tls.Config.RootCAs` in the test, or run in Docker |
| Node.js | `NODE_EXTRA_CA_CERTS=mocks/ca/ca.pem HTTPS_PROXY=http://localhost:8080 node app.js` (adds to the bundled roots). Built-in `fetch` ignores `HTTPS_PROXY` unless `NODE_USE_ENV_PROXY=1` (Node 24+); on older Node use `undici`'s `EnvHttpProxyAgent`; axios and got read `HTTPS_PROXY` themselves |
| Python requests / httpx | `REQUESTS_CA_BUNDLE=mocks/ca/ca.pem` (requests) or `SSL_CERT_FILE=mocks/ca/ca.pem` (httpx, urllib), plus `HTTPS_PROXY` |
| Java | `keytool -importcert -alias mockapot -file mocks/ca/ca.pem -keystore mock.jks -storepass changeit -noprompt`, then `-Djavax.net.ssl.trustStore=mock.jks -Dhttps.proxyHost=localhost -Dhttps.proxyPort=8080` |
| Docker | mount `mocks/ca/ca.pem` into the container, set the variables above, and use `HTTPS_PROXY=http://host.docker.internal:8080` (start mockapot with `-addr 0.0.0.0:8080`) |

To keep calls to hosts you do not mock going out for real, list them in
`NO_PROXY` (for example `NO_PROXY=localhost,127.0.0.1,.internal`).

## Limits

- Inside the tunnel only HTTP/1.1 is offered; clients that ask for HTTP/2 fall back to it.
- WebSockets and non-HTTP protocols in a tunnel are not supported.
- A client with certificate pinning (some mobile SDKs) refuses any CA but the real one.
