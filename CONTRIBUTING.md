# Contributing to WhatsApp MCP Extended

Thanks for your interest in contributing!

## Quick Start

```bash
# Clone
git clone https://github.com/felixisaac/whatsapp-mcp-extended
cd whatsapp-mcp-extended

# Start services
docker-compose up -d

# Watch logs for QR code
docker-compose logs -f whatsapp-bridge
```

## Development Setup

### Go Bridge (whatsapp-bridge/)

```bash
cd whatsapp-bridge
go run main.go
go test ./...
```

### Python MCP Server (whatsapp-mcp-server/)

```bash
cd whatsapp-mcp-server
uv sync
uv run python main.py

# Pre-commit checks
uv run python check.py
```

### Web UI (whatsapp-web-ui/)

```bash
cd whatsapp-web-ui
npm install
npm run dev
```

## Code Style

### Go
- Run `go fmt` before committing
- Follow standard Go conventions

### Python
- Use `ruff` for linting
- Use `mypy` for type checking
- Run `uv run python check.py` before committing

## Pull Requests

1. Fork the repo
2. Create a feature branch: `git checkout -b feature/my-feature`
3. Make your changes
4. Run tests and checks
5. Commit with clear messages
6. Push and open a PR

### Upstreaming & Downstream Fork Sync

`FelixIsaac/whatsapp-mcp-extended` actively maintains an automated downstream monitoring workflow (`.github/workflows/downstream-check.yml`) that tracks satellite forks. If you maintain a fork and build something useful:
- Open a PR directly to `main` — we actively review and merge high-quality community PRs!
- Mention your fork/feature in **Community Acknowledgements** so your work is credited across the ecosystem.

### PR Guidelines

- Keep PRs focused on a single feature/fix
- Update documentation if needed
- Add tests for new functionality
- Ensure all checks pass

## Reporting Issues

- Check existing issues first
- Include steps to reproduce
- Include error logs if applicable, after [taking private data out of them](docs/TROUBLESHOOTING.md#before-you-post-a-log)
- Specify your environment (OS, Docker version, etc.)

## Architecture

```
whatsapp-bridge/     # Go - WhatsApp connection, REST API
whatsapp-mcp-server/ # Python - MCP tools, Claude integration
whatsapp-web-ui/     # HTML/JS - Chat/contact/webhook UI
```

## Adding New MCP Tools

1. Add Go endpoint in `whatsapp-bridge/internal/api/handlers.go`
2. Add route in `whatsapp-bridge/internal/api/server.go`
3. Add Python function in `whatsapp-mcp-server/whatsapp.py`
4. Prefer extending an existing composable MCP tool in `whatsapp-mcp-server/main.py`
5. Add a new MCP tool only for a distinct user task, not a one-endpoint wrapper
6. Assign the tool to a `WHATSAPP_MCP_TOOLSETS` group and add title/annotations
7. Use `Literal[...]` for action/sort/status parameters where possible
8. Add/update `whatsapp-mcp-server/tests/test_main_tools.py`
9. Update README tool list and migration notes

## Questions?

Open an issue or discussion on GitHub.
