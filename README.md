# OURCOMPUTE — clients

**Free AI for all. Forever.** No subscriptions.

The node software that powers [ourcompute.org](https://ourcompute.org) — the people's
compute network. Install it on a machine with a GPU, contribute what you can, and the
community gets free AI. Your machine answers prompts from the network while you're idle;
the dashboard shows exactly what it's doing, live.

🖥️ **[ourcompute.org](https://ourcompute.org)** · [Contribute](https://ourcompute.org/contribute/) · [Dashboard](https://ourcompute.org/chat/)

## Install

```sh
curl -fsSL https://ourcompute.org/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://ourcompute.org/install.ps1 | iex
```

Then run `ourcompute setup` — it picks the biggest model your hardware can run, downloads
the engine, and registers your machine with the network. `ourcompute` opens the live
dashboard; `ourcompute gui` opens it in your browser.

## What it looks like

![The live node dashboard](docs/screenshots/dashboard.png)

## What's here

- `client/` — the Go node client: setup wizard, service installer, TUI dashboard, local GUI, engine runner
- `install.sh` / `install.ps1` — one-line installers
- `docs/` — screenshots and notes

## License

MIT — see [LICENSE](LICENSE).
