![AI Gateway Portable](cover.png)

# AI Gateway Portable

**Version 0.1** — All your free AI APIs behind one single API key.

AI Gateway Portable is a single, portable Windows program that pools several
free-tier AI providers behind one local, OpenAI-compatible API. You add your
free API keys once in its dashboard, then point any AI agent or app that
supports a custom OpenAI-compatible endpoint at one Base URL with one Gateway
Key — and every provider's models show up in a single model list.

When a free API hits its limit, the gateway does not just stop: it
automatically switches to the next key, then to a fallback model on another
provider, and tells you exactly what it switched from and to.

No installation, no Python, no Node, no Docker, no database. Double-click the
`.exe` and it runs.

## Features

- **One API for everything** — OpenAI-compatible `GET /v1/models` and
  `POST /v1/chat/completions` (streaming and non-streaming). Tools,
  `tool_choice`, `response_format` and other request fields are passed
  through unchanged.
- **Aggregated model list** — models from all configured providers appear as
  `provider/model` (for example `groq/llama-3.3-70b-versatile`), cached and
  tolerant of one provider being down.
- **Multiple keys per provider** — add several free keys for the same
  provider; they are used as a pool.
- **Automatic failover** — on rate limits (429), quota/billing errors
  (402/403), bad keys (401), timeouts, retired models (404), provider errors
  (5xx), connection failures and even empty 200 responses, the gateway moves
  to the next key, then to your configured fallback chain.
- **Smart cooldowns** — `Retry-After` and rate-limit reset headers (including
  Gemini's `retryDelay` in the error body and Cloudflare's daily-quota reset)
  are parsed; a limited key rests with a visible countdown in the dashboard
  and automatically returns to rotation when its limit resets. Remaining
  quota hints are shown before you hit the wall.
- **Clear notifications** — every switch is announced naming both sides, for
  example: *"The free API limit of Groq is full, so it has switched to
  OpenRouter."* Notifications appear as a dashboard banner and event log,
  in the console window, as an optional Windows toast notification, and in
  the `X-Gateway-Provider` / `X-Gateway-Fallback-From` response headers. The
  OpenAI response body format is never changed.
- **Dashboard** — add/edit/remove providers and keys, test a provider, browse
  and copy model names, test-chat with any model, watch live events and
  usage stats (requests, auto-switches, errors, tokens, average latency),
  and configure fallbacks and settings.
- **11 UI languages** — switch instantly from the Language dropdown; the
  choice is remembered (see [Languages](#languages)).
- **Portable** — one `.exe` (about 6.9 MB). Configuration lives in
  `config.json` next to the exe, so you can move the whole folder anywhere.
- **Local by default** — binds to `127.0.0.1` only. LAN access is an opt-in
  setting with a warning, and the dashboard itself always stays loopback-only.

## Supported providers

Preset providers (just paste your free key):

| Provider | Model prefix | Notes |
| --- | --- | --- |
| Groq | `groq/` | Free tier with per-model rate limits |
| Google Gemini | `gemini/` | Via Google's OpenAI-compatible endpoint |
| OpenRouter | `openrouter/` | Many `:free` models available |
| NVIDIA | `nvidia/` | NVIDIA NIM / build.nvidia.com models |
| Cloudflare Workers AI | `cloudflare/` | Needs your account ID in the Base URL; manual model list (no `/models` endpoint) |
| Cerebras | `cerebras/` | Trial access — labeled as trial in the dashboard |

You can also add **custom providers**: any service with an
OpenAI-compatible API (name + Base URL + key). If a provider has no
`/models` endpoint, you can type its model list manually in the dashboard.

## How it works

```text
Your AI Agent / App
        |
        |  Base URL: http://127.0.0.1:8787/v1
        |  API Key:  your Gateway Key (one key)
        v
  AI Gateway Portable  (this program, running on your PC)
        |
        +-- Groq               (your free keys, pooled)
        +-- Google Gemini      (your free keys, pooled)
        +-- OpenRouter         (your free keys, pooled)
        +-- NVIDIA             (your free keys, pooled)
        +-- Cloudflare Workers AI
        +-- Cerebras (trial)
        +-- Custom providers...
```

Your provider keys stay inside the gateway. Your agent only ever sees the
single Gateway Key and the combined `provider/model` list.

## Download and quick start

1. Download `AI-Gateway.exe` (or `AI-Gateway-Portable-v0.1.zip`, which
   contains the exe and this README) from this repository.
2. Put it in a folder of its own, for example `D:\AI-Gateway\`.
3. Double-click `AI-Gateway.exe`.
   - The exe is not code-signed, so Windows SmartScreen may appear. Click
     **More info**, then **Run anyway**.
   - A console window opens showing the Base URL and Gateway Key, and your
     browser opens the dashboard. **Keep the console window open** — closing
     it stops the gateway.
4. In the dashboard, paste your free API key(s) for each provider you use
   and click **Test** to check them.
5. Connect your AI agent as described below, pick a model, and chat.

On first run the gateway creates `config.json` next to the exe and generates
a random Gateway Key. If port 8787 is busy, it automatically uses the next
free port and shows the actual address in the console and dashboard.

## Dashboard guide

The dashboard opens at `http://127.0.0.1:8787/` and has these sections:

- **Connect your Agent** — the Base URL and Gateway Key to copy into your
  agent, plus a button to generate a new Gateway Key.
- **Status** — total requests, auto-switches, errors, tokens used and
  average response time.
- **Providers and API Keys** — for each provider: enable/disable, add and
  delete keys, see each key's state (available, or limit-full resting with a
  countdown), test the provider, and edit a manual model list for providers
  without a `/models` endpoint. Add custom providers at the bottom.
- **Models** — the aggregated `provider/model` list with search and Copy
  buttons.
- **Test Chat** — pick any model and send a message without leaving the
  dashboard.
- **Auto Fallback** — configure which model to switch to when a model's
  limit is full (see below).
- **Settings** — port, Windows notification on/off, LAN access on/off.
- **Notifications** — the live event log, including every automatic switch.
- **Language** — dropdown at the top-right to switch the UI language.

## Connecting an AI agent

In any agent or app that lets you add a custom OpenAI-compatible provider,
enter:

- **Base URL:** `http://127.0.0.1:8787/v1`
- **API Key:** the Gateway Key shown in the dashboard (starts with
  `sk-gateway-`)

Then choose a model by its full `provider/model` name, for example:

```text
groq/llama-3.3-70b-versatile
gemini/gemini-2.5-flash
openrouter/meta-llama/llama-3.3-70b-instruct:free
```

If your agent fetches the model list from `/v1/models`, all models from all
configured providers appear automatically. If it does not, type the model
name manually — copy it from the dashboard's Models section.

Example request:

```bash
curl http://127.0.0.1:8787/v1/chat/completions \
  -H "Authorization: Bearer sk-gateway-YOUR-KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "groq/llama-3.3-70b-versatile",
    "messages": [{"role": "user", "content": "Hello!"}]
  }'
```

Authentication accepts `Authorization: Bearer <Gateway Key>` or an
`x-api-key: <Gateway Key>` header.

## Automatic failover

Free tiers run out. When that happens mid-work, the gateway keeps you going:

1. **Next key** — if another key for the same provider and model is
   available, the request is retried with it.
2. **Fallback chain** — if all keys for that provider are limited, the
   request moves to the fallback models you configured, in order, on other
   providers.
3. **Global fallback** — models without their own chain use the global
   fallback list.
4. **Clear error** — only if everything is exhausted do you get an error,
   with a `Retry-After` hint for when capacity returns.

The limited key is put into cooldown for the duration the provider reports
(or a sensible default), shown with a countdown in the dashboard, and
automatically returns to rotation afterwards. Every switch is announced in
the dashboard, console, optional Windows toast, and the
`X-Gateway-Provider` / `X-Gateway-Fallback-From` response headers — naming
the provider whose limit filled up and the one now in use.

Failover triggers on 429, 402, 403, 401, 408, 404, 5xx, connection errors,
timeouts and empty 200 responses. A genuine client error (for example a
malformed 400 request) is returned as-is without switching.

**Streaming note:** failover happens before the first token is sent to your
agent. If a provider dies in the middle of a streamed answer, the gateway
surfaces an error and a notification instead of silently restarting the
answer and duplicating output.

### Configuring fallbacks

In the dashboard's **Auto Fallback** section, write one chain per line:

```text
groq/llama-3.3-70b-versatile = openrouter/meta-llama/llama-3.3-70b-instruct:free, gemini/gemini-2.5-flash
gemini/gemini-2.5-flash = groq/llama-3.3-70b-versatile
```

And a global fallback used by every other model:

```text
openrouter/openrouter/free
```

Tip: choose fallback models of similar capability so answers stay consistent
when a switch happens.

## Languages

The dashboard and notifications are available in 11 languages. Use the
**Language** dropdown at the top-right of the dashboard; switching is
instant (no restart), past notification entries are re-rendered in the new
language, and your choice is saved for next time.

1. မြန်မာ (Myanmar) — default
2. English
3. 中文简体 (Chinese Simplified)
4. ไทย (Thai)
5. Tiếng Việt (Vietnamese)
6. Bahasa Indonesia (Indonesian)
7. Bahasa Melayu (Malay)
8. Filipino
9. ខ្មែរ (Khmer)
10. ລາວ (Lao)
11. Tetum

Technical terms (Base URL, API Key, Provider, Model, Auto Fallback, and so
on) stay in English in every language so they match what you type into your
agent.

## API endpoints

| Endpoint | Description |
| --- | --- |
| `GET /v1/models` | Aggregated model list (`provider/model`), OpenAI format. Requires the Gateway Key. |
| `POST /v1/chat/completions` | Chat completions, streaming (SSE) and non-streaming, with failover. Requires the Gateway Key. |
| `GET /health` | Simple health check. |
| `GET /` | The dashboard (loopback only). |

## Configuration

All settings are stored in `config.json` in the same folder as the exe and
are normally edited through the dashboard. The file contains your Gateway
Key, port, language, notification/LAN settings, providers with their API
keys, and fallback chains. To move the gateway to another PC or folder,
copy the exe and `config.json` together. To start fresh, delete
`config.json` and run the exe again.

## Security notes

- **Your provider keys are stored in plain text** in `config.json` next to
  the exe. Never share that file, never commit it to Git, and treat the
  folder like a password. This repository's `.gitignore` excludes it.
- The gateway binds to `127.0.0.1` by default, so only programs on your own
  PC can reach it. If you enable **LAN access**, other devices on your
  network can use your free limits if they have the Gateway Key — only turn
  it on if you understand that. The dashboard itself always remains
  accessible from this PC only.
- The Gateway Key is generated randomly on first run and can be regenerated
  in the dashboard at any time. Provider keys are masked in the dashboard
  and never written to logs.
- The exe is **unsigned**, which is why SmartScreen warns on first run. You
  can build it yourself from the source in `src/` if you prefer.

## Building from source

The gateway is written in Go using only the standard library — no external
dependencies.

Requirements: Go 1.24 or newer.

```bash
cd src
go test ./...

# Windows portable exe
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o AI-Gateway.exe .

# Or run it directly on your current OS for development
go run .
```

## Limitations

- **Free quotas still apply.** The gateway pools and switches between your
  free keys; it cannot create quota that providers do not give you. Respect
  each provider's terms of service and rate limits.
- **Streaming failover** only happens before the first token (see above).
- **Windows only** for the prebuilt exe. The Go source itself is
  cross-platform, but the toast notifications and click-to-run experience
  are Windows-focused.
- **Translations are simple and direct**, not native-speaker reviewed;
  Tetum in particular is basic.
- **Token statistics** are counted precisely for non-streaming requests;
  streaming usage is not harvested from all providers.
- Model availability, names and free-tier limits change often — if a model
  disappears, the gateway fails over and the dashboard model list refreshes.

## FAQ

**Do I need to install anything?**
No. Double-click `AI-Gateway.exe`. Keep its console window open while you
use it; close the window to stop the gateway.

**Windows says "Windows protected your PC". Is it safe?**
That is SmartScreen warning about an unsigned exe. Click **More info** →
**Run anyway**. If you prefer, build the exe yourself from `src/`.

**Where do I get free API keys?**
From each provider's own console: Groq, Google AI Studio (Gemini),
OpenRouter, NVIDIA build.nvidia.com, Cloudflare Workers AI, and Cerebras.
Paste the keys into the dashboard — never share them with anyone.

**My agent does not show the model list. What do I do?**
Your agent may not fetch `/v1/models` for custom providers. Copy the exact
`provider/model` name from the dashboard's Models section and type it in
manually.

**What happens when every key is limited?**
You get a clear error with a retry hint, the dashboard shows each key's
cooldown countdown, and keys return to rotation automatically as their
limits reset.

**Can I use it from my phone or another PC?**
Enable LAN access in Settings, then use `http://<your-PC-IP>:8787/v1` with
the Gateway Key from the other device. Read the security notes first. The
dashboard stays on the PC itself.

**How do I change the language?**
Use the Language dropdown at the top-right of the dashboard. It applies
immediately and is remembered.

## Version

**Version 0.1** — first public release: portable single-exe gateway,
provider/key pooling, aggregated model list, automatic failover with
notifications and cooldowns, dashboard with test chat, and 11 UI languages.

## License

This project is licensed under the MIT License — see the [LICENSE](LICENSE) file for details.
