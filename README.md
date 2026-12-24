<div align="center">

  # serj-tubin.com
  ### experimentation sandbox app
  [![CI Actions Status](https://github.com/2beens/serj-tubin-com/workflows/CI/badge.svg)](https://github.com/2beens/serj-tubin-com/actions/workflows/ci-checks.yml)
  [![CodeQL Actions Status](https://github.com/2beens/serj-tubin-com/workflows/CodeQL/badge.svg)](https://github.com/2beens/serj-tubin-com/actions/workflows/codeql-analysis.yml?query=branch%3Amaster)
  [![Go Report Card](https://goreportcard.com/badge/github.com/2beens/serj-tubin-com)](https://goreportcard.com/report/github.com/2beens/serj-tubin-com)
  [![Go VulnCheck](https://github.com/2beens/serj-tubin-com/workflows/VulnCheck/badge.svg?branch=master)](https://github.com/2beens/serj-tubin-com/actions/workflows/vulncheck.yml?query=branch%3Amaster)
  
  Personal tech sandbox and testing site 🕵️‍♀️
  
  Hosted and available at: https://www.serj-tubin.com/
  
  (also at https://2beens.online 🤷🏼‍)

</div>

### Used tech 🛠
* Golang 🦫🩵to make this all happen 👨🏼‍💻
* `Dockerfile` and `docker/` folder contain configs for running the service stack within Docker
  * `cd docker && docker-compose up -d` to run it all
* Aerospike to store those visitor board messages 💿
    * there are better choices than Aerospike, I know, just wanted to test Aerospike
    * update: I am thinking to replace it for something else
    * update apr 2023: aerospike killed, using postgresql for visitor board messages
* Tried to use Elasticsearch Stack for logging and monitoring on a different server, but it was kinda hungry for memory, and exceeded the needs of this humble project (will try something else lighter)
  * 2023: Honeycomb, Prometheus/Grafana and Sentry are used now
* Used CloudFlare to put everything behind it, but only paid plans allowed passing of real client ip in the proxied requests
* ~~https://freegeoip.app~~ since 2022, ~~https://ipbase.com~~, dec 22: https://ipinfo.io
    * used for geo IP data
* http://api.openweathermap.org
    * used for weather data
* GitHub Workflow Actions for a part of CI/CD
    * unit testing
    * static code analysis
    * deploy on new release
* PostgreSQL to store blog posts and personal web history (netlog), notes, etc.
* Redis to store session data
* Prometheus is for metrics (then Grafana to visualize them)
* Honeycomb is for distributed tracing
* Sentry for error tracking and alerting
* VueJS (with Vuetify) to make the frontend part (was my first Vue project, so I don't like it that much)
    * source @ https://github.com/2beens/serj-tubin-vue
* ❗️ Disclaimer: some parts of the system are deliberately unoptimized or complicated for testing ☑️ / learning 👨🏼‍🏫 / trial 🛠 purposes
  * Moreover, some parts are quite old now and thus not very go idiomatic

### TODO: Observability (done ✅)
- use otel to collect and send metrics and tracing data
  - for metrics use Prometheus
  - for tracing use free Honeycomb plan
    - https://ui.honeycomb.io/serj-tubin-com/environments/test/send-data#

### Easiest way to run it: yes, Docker 🐳🐳🐳🐳
Backend, Postgres, Redis, and the file service:

```sh
cd docker
make up
```

The whole site (that stack, plus the Vue frontend and the Rust URL shortener):

```sh
make up-with-frontend
```

Same target works from `docker/` as well. Stop it with `make down-with-frontend`. Logs: `make logs-with-frontend`.

| | |
|---|---|
| Site | http://localhost:8080 |
| API | http://localhost:9000 |
| File box | http://localhost:1987 |
| URL shortener | http://localhost:9001 |
| Adminer | http://localhost:8088 |

Do not run `make up` and `make up-with-frontend` at the same time. They bind the same ports.

Log in on the site with the icon at the top right. Local Docker credentials:

- username: `todo`
- password: `todo`

### MCP
* **Gymstats MCP** – [Model Context Protocol](https://modelcontextprotocol.io/) server for Cursor (and other MCP clients) when developing the **gymstats** app. Exposes three tools: DB schema for gymstats tables, exercises for a time range, exercise types. Mounted at `/mcp` on the main backend (Streamable HTTP); protected by optional MCP secret or session auth.
* **How we use it:** Cursor is configured with the MCP server URL and auth; in any prompt we can ask the AI to use the gymstats MCP tools. The AI then calls the tools (e.g. `get_gymstats_context`, `get_exercises_for_time_range`) and uses the live data to answer. No copy-pasting schema or sample data — the model gets context directly from the backend.
* **Examples:** When working on the gymstats frontend or API, say *“Use the gymstats MCP to show me the DB schema for gymstats tables”* — the AI calls the MCP, gets the current schema from the database, and uses it to suggest types, queries, or UI changes. Or ask *“With the gymstats MCP, give me an overview of the gym activity I’ve done in the last 14 days”* to get a summary of recent exercise activity; that context helps the AI suggest better changes.

See [internal/gymstats/mcp/README.md](internal/gymstats/mcp/README.md) for Cursor setup and usage in prompts.
