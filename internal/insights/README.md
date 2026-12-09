# Account insights

Open `http://127.0.0.1:<port>/insights` in a browser on the machine that runs the proxy.
The page has two tabs. **Quota** shows how much plan quota your Claude and Codex accounts
have left and when it runs out. **Usage** shows how much each account is used.

## Quota tab

Each provider gets a pool. The pool adds up one limit window across its accounts:
six Claude accounts with 70% of their weekly limit left show "420% of 600%".
The pool counts each account by its plan size, in the provider's base plan, so it adds
quota rather than accounts:

| Provider | Base plan (100%) | Larger plans |
|---|---|---|
| Claude | Pro | Max 5x 500%, Max 20x 2000% |
| Codex | Plus | Pro $100 (`prolite`) 500%, Pro $200 (`pro`) 2000% |

A Claude Pro and a Max 5x make a 600% pool. Claude's plan comes from the account's
OAuth profile and is saved as `rate_limit_tier` in its auth file at login and at each
token refresh. Codex's is the `plan_type` from its login. Any other plan, such as a
Claude Team seat, and an account whose plan is not known yet count as 100%. The table
shows each account in its own percent and names its plan.
Pick the window (5-hour, 7-day, or a model-specific 7-day limit) on the pool card.

- **Chart.** A 7-day pool shows 14 days with now 3 days in; a 5-hour pool shows 2 days
  with now a quarter of the way in. Pools on the same window share that range. A pool on
  another window keeps its own span, and each card then shows its own dates. Use
  ‹ Today › above the first pool to move every pool by its own span. The solid line is
  the recorded pool and the dashed line the projection, both in the provider's color. "+N%" marks each reset, where an account returns to 100%;
  resets close together share one label ("+200%", or "6 resets" when many fall in one
  spot), and a label moved out of the way has a faint line back to its step. Hover or
  focus a label to see when, how much, and which accounts. The hatched area before
  "Recording since …" has no readings. Switch to Drain rate to plot how fast the
  pool drains in percent per hour instead.
- **Pool empty.** The first time every account would sit at 0% at once, or "Not by" the
  end of the 14-day forecast.
- **First empty.** The first account to reach 0%, and when (hover for which one).
- **Next reset.** The next reset and how much it adds to the pool.
- **Burn.** How fast the pool drained over the burn window (1h, 3h, or 6h). It reads
  "Not enough history" until the readings cover that window, and "2 of 4 measured"
  while only some accounts' readings do.

The dotted **Learned** line is a second prediction that learns from past usage:

- It learns what you use, not what one account used. It adds up the whole pool's
  usage (plan sizes applied) for each hour of the day over the last 28 days, weekdays
  and weekends apart once each has at least 3 days.
- Recent days count more: a day from a week ago counts half as much as today, so a
  rising or falling trend shows up within days instead of being averaged away.
- It spreads that usage over the accounts that still have quota, as the router does.
  When one account runs out, the others take over its share, and each account refills
  at its reset.
- The shaded band runs from a quiet day (10th percentile) to a busy day (90th
  percentile) of that history, as if every day ahead were like that. It appears once
  there are 5 whole days of history.

The legend shows how much a typical day uses. Hovering the chart shows the learned value
and the band next to the projection. Future usage does not change it.

How good is it? In a backtest on readings from Nov 24 to Dec 9, 2026, one week ahead the
Claude pool line was off by about 18 points (the current-burn projection: 71), and the
band held the real value 100% of the time. Codex usage was burstier and growing fast:
one week ahead its line was off by about 590 points of 2100 (current burn: 930), and the
band held the real value only about half the time. Read the band, not the line, when
usage comes in bursts.

The projection drains each account at its own burn rate, times the Future usage setting
(half, same as now, or double). An account stops at 0% and refills at each reset. The
stats look 14 days ahead. Until a burn is measured the projection assumes no further
usage, and the legend says so.

The table lists every account with the percent left in each window (the pool's window
first), when it resets, and its runway: time until it first reaches 0% in any of its
windows (the row says when another window, such as the 7-day limit, runs out first),
its next reset, and its burn. An account is named by the `label` in its auth file when
you set one, else by its email. Errors show a short reason ("Login expired — re-login");
hover it for the raw message. Disabled accounts are folded into one row at the end and
are never in the pool. Hover a row and clear its checkbox to leave it out of the pool.
Collapse hides a provider's table. Codex rows add **Credits & resets**: the account's paid
credit balance (kept until spent; Codex spends it once a plan limit is used up) and its
banked full resets with when the next one expires, in red within 3 days (hover for each
reset). The proxy reads them as that account from the same read-only endpoints the Codex
client uses (`/wham/usage`, `/wham/rate-limit-reset-credits`), at most every 10 minutes. An account with no reading for the window is listed
under the chart and is not counted, because its quota is unknown.

### Readings and their limits

Claude and Codex report quota in response headers. Each time a response carries
quota, the proxy records a reading if the value or the reset time changed.
A reading taken before its reset time has passed is treated as 100% after the reset,
until the next reading arrives. Before an account's first reading the chart holds that
first value, so the start of the history is approximate. With only one reading per
account the page says so: it shows the current point and a flat projection, because
no burn can be measured yet.

### Refresh quota

Refresh quota sends one minimal request through the selected account (the same
verification the management API runs: an isolated session and a tiny prompt) and
records the quota headers from its response. This uses a very small amount of that
account's quota. Refresh all, at the top of the page, does this for each enabled account
of every provider on screen, one at a time per provider.
A failed refresh shows its reason on the account row.

## Add an account or sign in again

Add account, at the top of the page, lists the providers you can sign in to: Claude,
Codex, Antigravity, Kimi, xAI, Devin, and Meta. Pick one and its sign-in page opens in a
new tab. When you finish there, the dialog says so, and the account shows up on the page.
Some providers show a code to type on their sign-in page.

An account whose login expired shows Re-login next to the error, and every card on the
Usage tab has one too. Re-login signs that same account in again and replaces its saved
login in place, so its label and history stay.

Sign-in uses the proxy's own OAuth flows, the same ones the management API offers, and
needs no management key. Closing the dialog before you finish cancels the sign-in.

## Usage tab

- Totals for the selected range (24h, 7d, 30d, 90d): requests, tokens, failure rate, and active accounts.
- A stacked chart of tokens over time. The eight busiest accounts get their own color, and the rest are grouped as "Other".
- One card per account, or a table: requests, tokens split into input, output, and cache, failures, average latency, last use, and the top models.

## Privacy controls

Emails are masked by default (`fe•••1@s•••.dev`). Select Show emails to see them.
The page remembers this choice, the theme (the sun/moon button cycles Auto, Light, and
Dark), and the other controls
in the browser's local storage.

## Storage

Next to the config file, in `usage/`:

- `YYYY-MM.jsonl`: one line per finished request. It holds the time, account ID, provider,
  model, token counts, latency, and whether the request failed.
- `quota-YYYY-MM.jsonl`: one line per quota change. It holds the time, account ID,
  provider, window name and length, used percent, and reset time.

Neither file holds prompts, responses, or credentials. On startup the proxy reads the
last 90 days of both. Delete the files to reset the history.

## Access

`/insights` needs no management key. It answers only requests from the same machine
(loopback address and a `localhost` or loopback `Host`) and refuses requests that a different
website sends through your browser. It returns HTTP 403 to everything else, even when the
server listens on `0.0.0.0`.

A reverse proxy or tunnel on the same machine defeats this check when it connects over
loopback and rewrites `Host` to `localhost` (for example nginx `proxy_set_header Host
localhost`, `cloudflared` `httpHostHeader`, or `ngrok --host-header=rewrite`). Anyone who
can reach that proxy can then read account emails, usage, and quota, and add
or re-login accounts. Do not expose the
proxy port that way, or block `/insights` at the reverse proxy.

`POST /insights/api/refresh` also requires `Content-Type: application/json` and an `Origin`
header that matches the host, so another website cannot make the proxy send requests.
For scripts:

```sh
curl -X POST http://127.0.0.1:8317/insights/api/refresh \
  -H 'Content-Type: application/json' -H 'Origin: http://127.0.0.1:8317' \
  -d '{"authID":"<auth file name>"}'          # or {"all":true,"provider":"claude"}
```

`{"all":true}` needs `provider` set to `claude` or `codex`. Each provider runs one sweep
at a time, and each account's check times out after 90 seconds.
