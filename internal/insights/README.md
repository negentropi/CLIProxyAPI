# Account insights

Open `http://127.0.0.1:<port>/insights` in a browser on the machine that runs the proxy.
The page shows how much each OAuth account is used and how close it is to its plan limit.

## What the page shows

- Totals for the selected range (24h, 7d, 30d, 90d): requests, tokens, failure rate, and active accounts.
- A stacked chart of tokens over time. The eight busiest accounts get their own color, and the rest are grouped as "Other".
- One card per account: status, plan quota windows with reset times, requests, tokens split into input, output, and cache, failures, average latency, last use, and the top models.
- Accounts with no usage in the range stay on the page, dimmed, so idle capacity is visible.

The page refreshes every 30 seconds. A Table view lists the same numbers in columns.

## Plan quota

Claude and Codex report quota in response headers. The proxy keeps the latest values per account,
so quota appears after an account serves its first request since the proxy started.
"observed 12m ago" is the age of that snapshot. When a window's reset time has passed,
the bar is faded because the value predates the reset.

## Storage

Each finished request appends one JSON line to `usage/YYYY-MM.jsonl` next to the config file.
On startup the proxy reads the last 90 days of these files. A line holds the time, account ID,
provider, model, token counts, latency, and whether the request failed. It holds no prompts,
responses, or credentials. Delete the files to reset the history.

## Access

`/insights` needs no management key. It answers only requests from the same machine
(loopback address and a `localhost` or loopback `Host`) and refuses requests that a different
website sends through your browser. It returns HTTP 403 to everything else, even when the
server listens on `0.0.0.0`.
