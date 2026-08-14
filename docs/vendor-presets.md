# Vendor presets

Ready-made mocks for six vendor APIs, written from each vendor's **public documentation only** (clean room: no code or mocks from any other company or project were used). Every stub file carries `metadata.docs` (the doc page it follows) and `metadata.source`.

```sh
mockapot -dir mocks -preset intercom,onesignal            # stubs only
mockapot -dir mocks -preset intercom -preset-spec         # + the Intercom OpenAPI description (2.14)
mockapot -dir mocks -preset amplitude,appsflyer,esputnik,google-analytics-admin,intercom,onesignal -chaos on
```

Files are only added, never overwritten, so edit them freely. Each stub is written once, pinned to the vendor's real API host, and every one has a twin `<file>-path.json` without the host under `/<preset>/...`.

- **Proxy mode** (`-proxy`): the service keeps `https://api.intercom.io/contacts/search`, goes through `HTTPS_PROXY` and trusts the CA (`docs/proxy-mode.md`). The host-pinned stubs answer.
- **Base path**: point the client's base URL at `http://localhost:8080/intercom` (so `/intercom/contacts/search`). Any host matches the twins. For Google that is `/google-analytics-admin/v1beta/properties/1000`.

## Latency and chaos

Latency is a log-normal delay per stub (`delayDistribution`), long-tailed like a real API. **All medians and sigmas are estimates**, not measurements of the vendors; there is no vendor-published latency. Typical picks: event ingestion 40-120 ms, reads 80-150 ms, writes 120-250 ms, searches and message sends 200-300 ms, sigma 0.5-0.6 (p99 about 3x the median). `-latency off` removes them, `-latency x3` simulates a degraded vendor.

Chaos rules are in the stubs and **off** unless mockapot runs with `-chaos on` (or `x3`). Rates are 1 % of requests (0.5 % for the privacy APIs, OpenDSR and S2S events). What each 429 looks like, and which parts are documented, is listed per vendor below.

Estimates and guesses are marked: "not verified" below, and in `metadata.notes` of each stub file.

## Amplitude

Preset `amplitude`. Stubs, in file order (validation and error stubs are separate rows):

| Endpoint (host + path) | Method | What | Doc | Latency median ms / sigma | Chaos |
|---|---|---|---|---|---|
| `api2.amplitude.com/batch` | POST | batch upload without api_key, 400 as documented | [doc](https://amplitude.com/docs/apis/analytics/batch-event-upload) | 120 / 0.6 | none |
| `api2.amplitude.com/batch` | POST | batch event upload | [doc](https://amplitude.com/docs/apis/analytics/batch-event-upload) | 120 / 0.6 | 1.0% 429 |
| `api2.amplitude.com/2/httpapi` | POST | httpapi upload without api_key, 400 as documented | [doc](https://amplitude.com/docs/apis/analytics/http-v2) | 60 / 0.5 | none |
| `api2.amplitude.com/2/httpapi` | POST | HTTP V2 event ingestion | [doc](https://amplitude.com/docs/apis/analytics/http-v2) | 60 / 0.5 | 1.0% 429 |
| `api2.amplitude.com/identify` | POST | Identify API (form-encoded) | [doc](https://amplitude.com/docs/apis/analytics/identify) | 60 / 0.5 | 1.0% 429 |
| `amplitude.com/api/2/deletions/users` | POST | User Privacy API v1, submit deletion requests | [doc](https://amplitude.com/docs/apis/analytics/user-privacy) | 150 / 0.5 | 0.5% 429 |
| `amplitude.com/api/2/deletions/users/[0-9]+/[0-9-]+` | DELETE | User Privacy API v1, remove an Amplitude ID from a job | [doc](https://amplitude.com/docs/apis/analytics/user-privacy) | 150 / 0.5 | 0.5% 429 |
| `amplitude.com/api/2/deletions/users` | GET | User Privacy API v1, list deletion jobs | [doc](https://amplitude.com/docs/apis/analytics/user-privacy) | 150 / 0.5 | 0.5% 429 |
| `privacy.amplitude.com/api/user-deletions/org/[^/]+/requests` | POST | User Privacy API v2, 400 when no ids are given | [doc](https://amplitude.com/docs/apis/analytics/user-privacy-v2) | 200 / 0.5 | none |
| `privacy.amplitude.com/api/user-deletions/org/[^/]+/requests` | POST | User Privacy API v2, submit deletion request (202) | [doc](https://amplitude.com/docs/apis/analytics/user-privacy-v2) | 200 / 0.5 | 0.5% 429 |
| `privacy.amplitude.com/api/user-deletions/org/[^/]+/requests/[^/]+` | GET | User Privacy API v2, get one deletion request | [doc](https://amplitude.com/docs/apis/analytics/user-privacy-v2) | 120 / 0.5 | 0.5% 429 |
| `privacy.amplitude.com/api/user-deletions/org/[^/]+/requests` | GET | User Privacy API v2, list deletion requests | [doc](https://amplitude.com/docs/apis/analytics/user-privacy-v2) | 150 / 0.5 | 0.5% 429 |
| `amplitude.com/api/2/usersearch` | GET | Dashboard REST user search, no match | [doc](https://amplitude.com/docs/apis/analytics/dashboard-rest) | 250 / 0.6 | none |
| `amplitude.com/api/2/usersearch` | GET | Dashboard REST user search | [doc](https://amplitude.com/docs/apis/analytics/dashboard-rest) | 250 / 0.6 | 1.0% 429 |

Hosts: US only (`api2.amplitude.com`, `amplitude.com`, `privacy.amplitude.com`). For the EU hosts (`api.eu.amplitude.com`, `analytics.eu.amplitude.com`, `privacy.eu.amplitude.com`) copy a stub file and change `host`; the `/amplitude/...` base path works for either region.

Chaos: HTTP V2 and batch answer the documented 429 body (`eps_threshold` 30 and 1000, `throttled_*`). Amplitude documents no rate-limit headers, so there are none. Identify, user search and the privacy APIs document a limit but no 429 body; those bodies are guesses (see "Not verified").

Not verified from public docs: the Identify success body (`success` is from memory of the live API); the 429 bodies of Identify, user search (and its `Retry-After` value) and the privacy APIs; the v1 privacy response wrapping (an array of jobs is inferred from the field list); the v2 list example (inferred from the single-request shape). `events_ingested` is always 1.

## AppsFlyer

Preset `appsflyer`. Stubs, in file order (validation and error stubs are separate rows):

| Endpoint (host + path) | Method | What | Doc | Latency median ms / sigma | Chaos |
|---|---|---|---|---|---|
| `hq1.appsflyer.com/api/gdpr/v1/opendsr_requests` | POST | OpenDSR create request (access / erasure / ...): 400 without subject_request_id | [doc](https://dev.appsflyer.com/hc/reference/create-opendsr-request) | 150 / 0.5 | none |
| `hq1.appsflyer.com/api/gdpr/v1/opendsr_requests` | POST | OpenDSR create request (access / erasure / ...) | [doc](https://dev.appsflyer.com/hc/reference/create-opendsr-request) | 150 / 0.5 | 0.5% 500 |
| `hq1.appsflyer.com/api/gdpr/v1/opendsr_requests/[^/]+` | GET | OpenDSR request status | [doc](https://dev.appsflyer.com/hc/reference/get-opendsr-request-status) | 100 / 0.5 | 0.5% 500 |
| `hq1.appsflyer.com/api/gdpr/v1/stub` | POST | OpenDSR test (stub) endpoint, create request: 400 without subject_request_id | [doc](https://dev.appsflyer.com/hc/reference/create-stub-opendsr-request) | 150 / 0.5 | none |
| `hq1.appsflyer.com/api/gdpr/v1/stub` | POST | OpenDSR test (stub) endpoint, create request | [doc](https://dev.appsflyer.com/hc/reference/create-stub-opendsr-request) | 150 / 0.5 | 0.5% 500 |
| `hq1.appsflyer.com/api/gdpr/v1/stub/[^/]+` | GET | OpenDSR test (stub) endpoint, request status | [doc](https://dev.appsflyer.com/hc/reference/get-stub-opendsr-request-status) | 100 / 0.5 | 0.5% 500 |
| `api3.appsflyer.com/inappevent/[^/]+` | POST | S2S in-app event without appsflyer_id, 400 | [doc](https://dev.appsflyer.com/hc/reference/s2s-events-api3-post) | 70 / 0.5 | none |
| `api3.appsflyer.com/inappevent/[^/]+` | POST | S2S in-app event (API v3) | [doc](https://dev.appsflyer.com/hc/reference/s2s-events-api3-post) | 70 / 0.5 | 0.5% 500 |

AppsFlyer documents **no rate limit and no 429** for S2S events or OpenDSR, so the chaos rules are the documented server errors instead: `500 Internal Server Error` (S2S) and the e511 "Internal problem. Wait 60 mins and try again" error (OpenDSR; its HTTP status 500 is inferred, the docs list e511 only as a code). The OpenDSR endpoints cover create, status and the stub (test) endpoint; cancel, report download and the batch endpoints (`/opendsr_requests/batch`, `/stub/batch`) are documented but not stubbed.

Not verified: the production create endpoint answering 201 (taken from the stub endpoint page; the production page was not read), the value formats of `expected_completion_time` and `encoded_request`. S2S auth is a header named `authentication`; the stub does not check it.

## eSputnik

Preset `esputnik`. Stubs, in file order (validation and error stubs are separate rows):

| Endpoint (host + path) | Method | What | Doc | Latency median ms / sigma | Chaos |
|---|---|---|---|---|---|
| `esputnik.com/api/v1/contact` | DELETE | delete a contact (erase=true or false) | [doc](https://docs.esputnik.com/reference/deletecontact-1) | 120 / 0.6 | 1.0% 429 |
| `esputnik.com/api/v1/contact/[0-9]+` | GET | get a contact by id | [doc](https://docs.esputnik.com/reference/getcontact-1) | 80 / 0.5 | 1.0% 429 |
| `esputnik.com/api/v1/contact` | POST | add or update a contact | [doc](https://docs.esputnik.com/reference/addcontact-1) | 120 / 0.6 | 1.0% 429 |
| `esputnik.com/api/v1/contacts` | POST | bulk add or update contacts (async) | [doc](https://docs.esputnik.com/docs/api-methods-for-add-contacts) | 180 / 0.6 | 1.0% 429 |
| `esputnik.com/api/v[123]/event` | POST | generate an event (v1, v2, v3) | [doc](https://docs.esputnik.com/reference/registerevent_2) | 60 / 0.5 | 1.0% 429 |
| `esputnik.com/api/v1/message/email` | POST | send an email message | [doc](https://docs.esputnik.com/reference/sendemail-1) | 200 / 0.6 | 1.0% 429 |
| `esputnik.com/api/v1/message/[0-9]+/smartsend` | POST | send a prepared message (smartsend) | [doc](https://docs.esputnik.com/reference/sendextendedpreparedmessage-1) | 200 / 0.6 | 1.0% 429 |

Host: `esputnik.com` (the docs use it; `api.esputnik.com` redirects). Auth is HTTP Basic; the stubs do not check it.

Chaos: `429` with the text `System limit reached`, the message the rate-limit page documents (200 requests/s default, 350/s events, hourly limits for single emails and for `erase=true`). The page documents no body format and no headers, so `text/plain` and the absence of `Retry-After` are guesses. Hourly limits are not counted by the stubs.

Not verified: the event endpoints have no documented success body (empty 200 assumed); the bulk `/contacts` response is named only by `asyncSessionId` (UUID string is a guess); `subscribe`, contact search, `GET /contacts/{id}` 404 are not stubbed (no documented body). Contact ids are the fixed number 1001234.

## Google Analytics Admin API (+ Measurement Protocol)

Preset `google-analytics-admin`. Stubs, in file order (validation and error stubs are separate rows):

| Endpoint (host + path) | Method | What | Doc | Latency median ms / sigma | Chaos |
|---|---|---|---|---|---|
| `analyticsadmin.googleapis.com/v1(beta\|alpha)/properties/[0-9]+` | GET | properties.get | [doc](https://developers.google.com/analytics/devguides/config/admin/v1/rest/v1beta/properties/get) | 120 / 0.5 | 1.0% 429 |
| `analyticsadmin.googleapis.com/v1beta/properties` | GET | properties.list without the required filter, 400 | [doc](https://developers.google.com/analytics/devguides/config/admin/v1/rest/v1beta/properties/list) | 100 / 0.5 | none |
| `analyticsadmin.googleapis.com/v1beta/properties` | GET | properties.list | [doc](https://developers.google.com/analytics/devguides/config/admin/v1/rest/v1beta/properties/list) | 150 / 0.5 | 1.0% 429 |
| `analyticsadmin.googleapis.com/v1alpha/properties/[0-9]+:submitUserDeletion` | POST | properties.submitUserDeletion | [doc](https://developers.google.com/analytics/devguides/config/admin/v1/rest/v1alpha/properties/submitUserDeletion) | 250 / 0.6 | 1.0% 429 |
| `www.google-analytics.com/mp/collect` | POST | Measurement Protocol collect | [doc](https://developers.google.com/analytics/devguides/collection/protocol/ga4/reference) | 40 / 0.5 | none |
| `www.google-analytics.com/debug/mp/collect` | POST | Measurement Protocol validation server | [doc](https://developers.google.com/analytics/devguides/collection/protocol/ga4/validating-events) | 60 / 0.5 | none |

Admin API: properties get (v1beta and v1alpha), list (v1beta, `filter` required), submitUserDeletion (v1alpha only, as documented).

**Measurement Protocol is included** (`www.google-analytics.com/mp/collect` and `/debug/mp/collect`): it is the other half of "GA data in, GA admin out" for a service, and it belongs to the same Google product. Under the base path they are `/google-analytics-admin/mp/collect`. It has no documented rate limit, so no chaos rule.

Chaos on the Admin stubs: `429` with the standard Google error body (`RESOURCE_EXHAUSTED`). The Admin quota page (1200 requests/min/project, 600/min/user, 600 writes/min, 500 user deletions/day/property) does not name the error format; the standard Google error model is used and the message text is a guess.

Not verified: `204` for `/mp/collect` (docs say "2xx"); the 400 for a missing `filter` (inferred from "required"). The debug endpoint always answers "no validation messages".

## Intercom

Preset `intercom`. Stubs, in file order (validation and error stubs are separate rows):

| Endpoint (host + path) | Method | What | Doc | Latency median ms / sigma | Chaos |
|---|---|---|---|---|---|
| `api.intercom.io/contacts` | POST | create contact | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/contacts/createcontact) | 180 / 0.6 | 1.0% 429 |
| `api.intercom.io/contacts/[^/]+` | DELETE | delete contact | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/contacts/deletecontact) | 150 / 0.5 | 1.0% 429 |
| `api.intercom.io/contacts/[^/]+` | GET | get contact | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/contacts/showcontact) | 100 / 0.5 | 1.0% 429 |
| `api.intercom.io/contacts` | GET | list contacts | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/contacts/listcontacts) | 150 / 0.5 | 1.0% 429 |
| `api.intercom.io/contacts/search` | POST | search contacts by email (field=email) | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/contacts/searchcontacts) | 300 / 0.6 | 1.0% 429 |
| `api.intercom.io/contacts/search` | POST | search contacts | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/contacts/searchcontacts) | 300 / 0.6 | 1.0% 429 |
| `api.intercom.io/contacts/[^/]+` | PUT | update contact | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/contacts/updatecontact) | 180 / 0.6 | 1.0% 429 |
| `api.intercom.io/conversations/[^/]+` | GET | retrieve a conversation | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/conversations/retrieveconversation) | 150 / 0.5 | 1.0% 429 |
| `api.intercom.io/conversations` | GET | list conversations | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/conversations/listconversations) | 200 / 0.6 | 1.0% 429 |
| `api.intercom.io/events` | POST | submit a data event (202) | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/data-events/createdataevent) | 120 / 0.5 | 1.0% 429 |
| `api.intercom.io/.*` | ANY | any request without Authorization, 401 | [doc](https://developers.intercom.com/docs/references/rest-api/api.intercom.io/contacts/showcontact) | 40 / 0.4 | none |

Spec: `-preset-spec` downloads the Intercom OpenAPI description 2.14 (`descriptions/2.14/api.intercom.io.yaml`) from `intercom/Intercom-OpenAPI`, commit `43011e3953a4478d6ffe5911f8867c94cd509b9d` (2026-12-03). The repository is MIT licensed (`LICENSE.md`, Copyright 2022 Intercom, Inc.; the spec header also says MIT). It is downloaded at start by the user, not vendored into this repo. Without `-preset-spec` only the stubs below answer. Stub shapes follow the examples in that description.

Chaos: `429` with `X-RateLimit-Limit: 167`, `X-RateLimit-Remaining: 0`, `X-RateLimit-Reset` (a fixed example) and an `error.list` body with code `rate_limit_exceeded`, message "Exceeded rate limit of 167 in 10_seconds" (documented). The page shows only code and message; the surrounding `error.list` shape is the documented error object. The mock sends rate-limit headers only on 429s, not on every response.

Behaviour: every request without an `Authorization` header gets the documented 401; any token is accepted. Every contact/conversation id exists. Contact ids are UUIDs (real ones are 24 hex characters). Search on `field: email` returns one contact with that email; other queries return one fixed contact.

## OneSignal

Preset `onesignal`. Stubs, in file order (validation and error stubs are separate rows):

| Endpoint (host + path) | Method | What | Doc | Latency median ms / sigma | Chaos |
|---|---|---|---|---|---|
| `api.onesignal.com/notifications` | POST | create notification (push send) | [doc](https://documentation.onesignal.com/reference/create-notification) | 200 / 0.6 | 1.0% 429 |
| `api.onesignal.com/notifications` | POST | create notification with idempotency_key (echoed as external_id) | [doc](https://documentation.onesignal.com/reference/push-notification) | 200 / 0.6 | 1.0% 429 |
| `api.onesignal.com/notifications` | POST | create notification without contents, 400 | [doc](https://documentation.onesignal.com/reference/push-notification) | 100 / 0.5 | none |
| `api.onesignal.com/notifications/[^/]+` | GET | view notification | [doc](https://documentation.onesignal.com/reference/view-notification) | 120 / 0.5 | 1.0% 429 |
| `api.onesignal.com/apps/[^/]+/users/by/[^/]+/[^/]+/subscriptions` | POST | create subscription for a user | [doc](https://documentation.onesignal.com/reference/create-subscription) | 150 / 0.6 | 1.0% 429 |
| `api.onesignal.com/apps/[^/]+/subscriptions/[^/]+` | PATCH | update subscription | [doc](https://documentation.onesignal.com/reference/update-subscription) | 120 / 0.5 | 1.0% 429 |
| `api.onesignal.com/apps/[^/]+/users` | POST | create user (identity + subscriptions) | [doc](https://documentation.onesignal.com/reference/create-user) | 150 / 0.6 | 1.0% 429 |
| `api.onesignal.com/apps/[^/]+/users/by/[^/]+/[^/]+` | GET | view user by alias | [doc](https://documentation.onesignal.com/reference/view-user) | 100 / 0.5 | 1.0% 429 |
| `api.onesignal.com/apps/[^/]+/users/by/[^/]+/[^/]+` | PATCH | update user by alias (202) | [doc](https://documentation.onesignal.com/reference/update-user) | 150 / 0.6 | 1.0% 429 |

Spec: **not vendored.** `OneSignal/api` (the repo that holds `api.json`) has no license file, GitHub reports none, and its last commit is 2023-08-01, so the spec is both unlicensed and older than the current User Model API. The stubs are written from the documentation pages only.

Chaos: `429` with `Retry-After` (always sent per the docs; the 5 s value is an estimate) and the documented body `{"errors":["API rate limit exceeded"]}` on notifications, `{"errors":[{"code":"Rate Limit Exceeded","title":"API rate limit exceeded"}]}` on the user/subscription endpoints.

Auth: `Authorization: Key <REST API key>` per the docs; the stubs accept any value or none. `idempotency_key` on create is echoed as `external_id`.

Not verified: the 400 for a missing `contents` fires when none of `contents`, `template_id`, `email_subject`, `email_body` is in the body (a simplification); the 202 "subscription transferred" case and the 409 alias conflict are not simulated.

## Tests

`internal/server/vendor_presets_test.go` applies every preset into a temp dir and calls each endpoint twice: with the vendor host (as the proxy sends it) and under `/<preset>/`. It also checks that every written file has `metadata.docs` starting with `https://`, a log-normal delay and the source line, that a second apply writes nothing, that chaos (`x100`) answers the documented 429s, and that Intercom works end to end through `-proxy` with a client that trusts the CA.
