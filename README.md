MinifluxNg
==========

> **已归档 · Archived**
>
> 信息太多了，每天追着未读列表跑，挺累的。我试过让 AI 给文章打分，可它很难猜中我今天想读什么。
>
> 以后就关注几个有意思的活人，看看他们在做什么、怎么想。需要什么信息，我就主动去找。对我来说，已经不需要 RSS 了。
>
> Keeping up with my feeds wore me out. I tried using AI to rank articles, but it struggled to tell what I’d want to read on any given day.
>
> I’ll follow a few people I find interesting, see what they’re working on, and hear what they think. When I need information, I’ll go looking for it. I no longer need RSS.

MinifluxNg is a fork of [Miniflux](https://github.com/miniflux/v2) — a minimalist and opinionated feed reader — with additional features for AI-powered reading, web scraping, and JavaScript rendering.

Fork Features
-------------

### Reading brief

- Choose a 3- or 10-minute brief. Follow developing stories with linked sources and the last report you read. All articles, folded items and the unread list remain accessible.
- Opening the brief uses stored results. The optional synthesis covers up to 12 highlighted sources. Each provider attempt counts toward six synthesis requests per rolling 24 hours. Finishing a brief keeps articles unread unless you opt in.
- Configure OpenAI-compatible models in priority order in AI settings. Input, output and context limits apply per model. The request planner conservatively budgets one token per UTF-8 byte plus chat framing.
- Background processing checks embeddings and learned preferences first. High-confidence likely rejections with repeated explicit feedback can use a labeled excerpt. Other articles share requests in groups of up to four, retaining separate watch checks, rankings and feedback.
- The 14-day report tracks requests, failures, cache hits and provider-reported tokens. Matching results can be reused within a user's account for seven days. Forced backfill bypasses that cache.

### Web Scraper Engine

- Subscribe to any website without RSS — extract articles using CSS selectors (HTML) or gjson paths (JSON).
- Pagination support for both HTML (regex) and JSON (gjson path) sources.
- Feed source type selector: choose between RSS/Atom/JSON Feed or Web Scraper per subscription.

### Browser TLS Handshake

- Standard HTTPS fetching uses upstream [uTLS](https://github.com/refraction-networking/utls) with its Chrome ClientHello preset, including through HTTP, HTTPS, and SOCKS5 proxies.
- Certificate validation, private-network restrictions, and the per-feed HTTP/2 setting still apply. HTTP/2 frames and HTTP headers are not browser-impersonated; this does not execute JavaScript or solve CAPTCHA challenges.

### JavaScript Rendering (Moli)

- The Docker image includes [Moli](https://github.com/lexmount/moli) v1.1.32. Set `MOLI_ENABLED=1` and enable JavaScript rendering on the feeds that need it. For a custom installation, set `MOLI_BINARY_PATH` (default `/usr/bin/moli`).
- Standard feeds use Go HTTP. For selected feeds, Moli renders Web Scraper listings and article pages. RSS/Atom feed documents still use HTTP. Enable original content fetching to render RSS articles automatically.
- Each render uses an isolated temporary directory. [Defuddle](https://github.com/kepano/defuddle) extracts article content from the rendered DOM locally. Failed renders never trigger another fetch or launch another browser.
- Direct access to private networks is blocked by default. Only set `MOLI_ALLOW_PRIVATE_NETWORKS=1` for trusted deployments that require it. When a proxy resolves target hostnames, the proxy must enforce its own network restrictions.
- Upgrades recognize `OBSCURA_ENABLED` and `OBSCURA_ALLOW_PRIVATE_NETWORKS` as deprecated aliases. Old binary paths and browser-specific flags are ignored.

Upstream Features
-----------------

All features from upstream Miniflux are included. See the [official documentation](https://miniflux.app/docs/) for details on:

- Feed formats (Atom, RSS, JSON Feed), OPML import/export
- Privacy & security (tracker removal, CSP, media proxy)
- 25+ third-party integrations, including [Gotify](https://gotify.net/)
- Fever & Google Reader API compatibility
- Passkeys, OAuth2, OpenID Connect authentication
- Keyboard shortcuts, themes, responsive design
- Single Go binary, PostgreSQL only, minimal resource usage

Documentation
-------------

- Upstream docs: <https://miniflux.app/docs/>
- [Configuration](https://miniflux.app/docs/configuration.html)
- [API Reference](https://miniflux.app/docs/api.html)
- [Rewrite and Scraper Rules](https://miniflux.app/docs/rules.html)

Credits
-------

- Upstream: [Miniflux](https://github.com/miniflux/v2) by Frédéric Guillot
- Distributed under Apache 2.0 License
