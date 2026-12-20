# Contributing to MinifluxNg

MinifluxNg is a fork of [Miniflux](https://github.com/miniflux/v2). Contributions that belong to upstream (bug fixes, core improvements) should go to the upstream project first.

Fork-specific contributions (AI summary, web scraper, Moli JS rendering) are welcome here.

## Development Setup

### Requirements

- **Git**
- **Go >= 1.26.4**
- **PostgreSQL**
- **Node.js >= 18** (for Defuddle content extraction in JS rendering)
- [Moli](https://github.com/lexmount/moli) v1.1.32 (optional, for JS rendering tests)

### Getting Started

1. **Clone the repository:**
   ```bash
   git clone https://github.com/naiba-forks/miniflux.git
   cd miniflux
   ```

2. **Build the application binary:**
   ```bash
   make miniflux
   ```

3. **Set up Defuddle** (needed for JS rendering):
   ```bash
   git clone --depth 1 https://github.com/kepano/defuddle /tmp/defuddle
   cd /tmp/defuddle && npm ci && npm run build
   ln -s /tmp/defuddle /usr/share/miniflux/defuddle
   ```

4. **Run locally in debug mode:**
   ```bash
   make run
   ```

### Database Setup

```bash
docker run --rm --name miniflux2-db -p 5432:5432 \
  -e POSTGRES_DB=miniflux2 \
  -e POSTGRES_USER=postgres \
  -e POSTGRES_PASSWORD=postgres \
  postgres
```

## Code Quality

```bash
make lint    # requires staticcheck and golangci-lint
make test
# With Moli and Defuddle installed
MOLI_BINARY_PATH=/usr/bin/moli go test -tags moli ./internal/reader/headless
# With TEST_DATABASE_URL pointing to a disposable PostgreSQL database
MOLI_ENABLED=1 MOLI_ALLOW_PRIVATE_NETWORKS=1 MOLI_BINARY_PATH=/usr/bin/moli \
  go test -tags moli -count=1 -run '^TestMoliWebScraperSubscription$' ./internal/api
make integration-test
make clean-integration-test
```

## Pull Request Guidelines

- Focus on a single issue or feature
- Include tests for new functionality
- Follow existing code style and patterns
- Commit messages follow [Conventional Commits](https://www.conventionalcommits.org/)
- No unnecessary dependencies
- No breaking changes without discussion
