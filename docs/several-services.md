# Several services in one run

One mockapot process can stand in for every external API a service calls.
A stub is matched on host and path, so `/v1/users` on two APIs is two stubs
in the same `mappings/` dir. Pick the way that fits how the service finds
its APIs.

## 1. Base URLs you can set: presets under a path prefix

```sh
mockapot -dir mocks -preset github,intercom,onesignal
```

Every vendor preset stub is also written under `/<preset>/`, so one port
serves all of them. Point each base URL at its prefix. The GitHub preset is
the exception: it already answers on GHES `/api/v3/...` and api.github.com
paths, so its base URL is `http://localhost:8080/api/v3` (or the root).

```sh
GITHUB_API_URL=http://localhost:8080/api/v3   # GitHub keeps its own paths
INTERCOM_BASE_URL=http://localhost:8080/intercom
ONESIGNAL_API_URL=http://localhost:8080/onesignal
```

```sh
curl localhost:8080/intercom/contacts/abc -H 'Authorization: Bearer test'
curl -X POST localhost:8080/onesignal/notifications -H 'Authorization: Key test' -d '{}'
```

## 2. URLs baked into an SDK: proxy mode

Keep the real hosts. mockapot answers as a proxy and picks the stub by the
host the request was meant for.

```sh
mockapot -dir mocks -proxy -preset github,intercom
HTTPS_PROXY=http://localhost:8080 SSL_CERT_FILE=mocks/ca/ca.pem ./my-service
```

Per-language CA setup is in [proxy-mode.md](proxy-mode.md).

## 3. Your own APIs: pin stubs to a host

```json
{
  "request":  {"method": "GET", "host": "api.stripe.com", "urlPath": "/v1/charges"},
  "response": {"status": 200, "jsonBody": {"data": []}}
}
```

Faster than writing them by hand: record real traffic for all hosts at once,

```sh
mockapot -dir mocks -proxy -record proxy
```

or import a browser HAR with host pinning:

```sh
curl -X POST 'localhost:8080/__admin/import/har?host=true' --data-binary @session.har
```

## Seeing which service a request went to

In the dashboard (`/__ui/`) every request answered by a preset carries the
preset's name as a label, and the filter box matches it (`intercom` shows only
Intercom calls). In proxy mode the row also shows the target host in grey
before the path. The journal API has the same data: `preset` and `host` in
`GET /__admin/requests`.
