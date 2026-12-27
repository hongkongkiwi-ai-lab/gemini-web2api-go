# Choosing a Google account for text requests

By default, the proxy keeps its existing rotation. No configuration change is required.

To set up more than one policy in OpenBot, add this object to the top level of your existing `config.json`. Replace the example IDs with the numeric IDs from the Cookie pool and restart the service. Keep your existing database and key settings.

```json
{
  "account_routing": {
    "mode": "legacy",
    "accounts": {"1": "free", "2": "ultra"},
    "models": {"gemini-4-hydrogen-thinking": "paid"},
    "endpoints": true
  }
}
```

The example leaves `/v1` unchanged and enables extra OpenAI-compatible base URLs. In OpenBot, create a custom provider for each policy you want. Use the same key and host, for example `http://127.0.0.1:8083/routing/free/v1`. Model IDs stay the same.

| Base path | Selection |
| --- | --- |
| `/v1` | Uses the configured mode. Default is `legacy`. |
| `/routing/legacy/v1` | Existing rotation across all enabled accounts, with existing anonymous settings. |
| `/routing/prefer/v1` | Try accounts matching the model rule first. Allow other accounts when necessary. |
| `/routing/strict/v1` | Require the model rule. No fallback outside its account group. |
| `/routing/free/v1` | Only accounts marked free, regardless of the model rule. |
| `/routing/paid/v1` | All declared paid accounts, including Plus, Pro and Ultra. |
| `/routing/plus/v1` | Plus, Pro or Ultra. |
| `/routing/pro/v1` | Pro or Ultra. |
| `/routing/ultra/v1` | Only accounts marked Ultra. |

### Model rules

The built-in preferences are free for Hydrogen and Flash, paid for Helium, Pro or higher for Neon and 3.1 Pro, and Ultra for Carbon and Argon. These are routing choices. Google determines actual availability. Keep `strict_model` enabled to reject a different model reported by Google.

Use `models` to override the rule for an exact requested ID. For example, the sample configuration prefers paid accounts for explicit Hydrogen Thinking requests. A reasoning parameter on the plain Hydrogen ID keeps that ID's routing rule. Omit `models` or use an empty object to keep the defaults.

Within each group, healthier accounts go first, then the least recently used. Existing model cooldowns, context limits and proxy binding still apply. Prefer can send the same prompt to multiple accounts. If an ID has no declaration, Prefer uses the last tier observed by this process when available, then falls back to normal rotation. An unknown paid tier qualifies as paid only. A cold start can therefore use a different plan. Declare IDs for predictable first requests.

Strict and fixed routes use only explicit account declarations. They never use anonymous fallback. A missing matching account returns HTTP 503 on OpenAI text generation when the model resolves. Cooldowns or an unavailable model can fail separately. Discovery on fixed routes checks for a matching pool and lists text model IDs without promising access to every model. Check your mappings whenever you replace a cookie, change a plan or recreate the database.

### Scope

The optional URLs support model discovery, Chat Completions and Responses. They share the API key and let any trusted key holder choose the route, including legacy. Leave `endpoints` false if callers should only use the configured policy. The global mode also applies to Gemini and Anthropic text generation. Media models, video jobs and the admin interface retain their existing behavior. Routing is independent of billing limits. Use separate instances and credentials if clients need isolated access.

### Verified model discovery

Set `account_routing.verified_discovery` to `true` and restart to filter OpenAI model lists on fixed, prefer and strict routes. The default is off. Legacy discovery stays unchanged. An explicit request can still try an unlisted model, subject to normal routing and access checks.

Discovery looks at the latest reported result for each enabled account and exact requested model ID among up to 4,096 recent HTTP 200 or 429 results in the past 24 hours. A matching successful upstream name on one eligible account qualifies. A later reported mismatch or 429 removes that account's evidence until another success. A new pool can start with an empty list. Use a direct test request to populate it, then refresh models in the client. No background prompts are sent. Use a new account ID when switching identities to avoid inheriting earlier results. Discovery does not verify individual reasoning levels or guarantee future quota.

Strict model mismatches keep HTTP 429 and code `model_downgraded`. The error type is `model_unavailable` unless Google's usage data confirms exhausted quota for the cooling accounts. A missing declared plan still produces HTTP 503 with `account_route_unavailable`.
