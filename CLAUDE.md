# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

WeirdTrickle is based on MagiTrickle, a DNS-based traffic routing utility for routers (Entware/OpenWrt). It intercepts DNS queries via a MITM proxy, caches resolved IPs, matches them against domain rules, and programs iptables/ipset to route matched traffic through a specified network interface.

The package name `magitrickle`, service `S99magitrickle`, binary `magitrickled`, Go module `magitrickle` and configuration paths intentionally retain their original names so existing installations can upgrade without moving their settings. User-facing names and project links use WeirdTrickle.

## Build System

The project uses a Makefile with stamp-based incremental builds. Before building, copy and configure `.config.example` to `.config`:

```sh
cp .config.example .config
# Edit PLATFORM, TARGET, GOOS, GOARCH etc.
```

Key make targets:
```sh
make all              # download deps + build + package
make build            # build backend and frontend only
make build_backend    # Go binary only
make build_frontend   # Svelte frontend only
make package          # create .ipk / .apk packages
make swagger          # regenerate docs/swagger.yaml with pinned Swag v1.16.6
make clean            # remove all build artifacts
make clear            # remove build dir for current PLATFORM/TARGET + frontend dist
```

Build outputs land in `.build/<PLATFORM>_<TARGET>/`. The final packages appear in `.build/`.

Two supported platforms (set via `PLATFORM` in `.config`):
- `entware` — Keenetic and similar; targets like `mipsel-3.4`, `aarch64-3.10`. The `_kn` suffix targets add `entware_kn` build tag and require `socat`.
- `openwrt` — targets like `aarch64_cortex-a53`.

Backend binary is compressed with UPX during build (skipped for riscv64, mips64, mips64le, loong64).

## Backend

**Entry point**: `src/backend/cmd/magitrickled/main.go`  
**Go module**: `magitrickle` (Go 1.26.12; see `go.mod`)

Run tests:
```sh
cd src/backend
go test -race -tags testing ./...  # unit/API/firewall regression tests on Linux
go vet -tags testing ./...
go test -tags testing ./models/... # single package
```

### Architecture

The root package (`src/backend/*.go`) contains the `App` struct — the central coordinator:

- **`app.go`** — `App` struct and CRUD methods for groups and subscriptions
- **`config.go`** — validates YAML and schema compatibility before applying it. Failed loads prevent startup and saving over the original file. Saves stream the rule lists to a temporary file before atomic rename. `config/read.go` reads rule lists in exactly that format line by line and leaves everything else, including hand-edited lists, to yaml/v2; both ways must give the same result. When changing the group or subscription schema, update `config/write.go`, `config/read.go` and their tests.
- **`start.go`** — `App.Start()`: wires up DNS MITM proxy, iptables helper, HTTP/Unix API servers, and the netlink watcher
- **`network_subscription.go`**, **`netlink.go`** — reconnect closed netlink subscriptions with bounded backoff, reconcile current routes and `ip rule` entries and refresh LAN DNS destinations without stopping the daemon or releasing failed rollbacks
- **`dns.go`**, **`dns_snapshot.go`** — DNS hooks and a conservative prefilter; matching addresses must be routed before returning a usable answer, including pending subscription rules without `Spec.Model`
- **`rule_set.go`** — `RuleSet` wraps a group spec with ipset + iptables lifecycle (Enable/Disable); its internal `sync` rebuilds the set from subnet rules and cached DNS addresses (`netip.Prefix`; the family selects the `_4`/`_6` set)
- **`routing_restore.go`** — immutable rollback-error snapshots, recovery backoff (1–15 minutes) and runtime status; healthy maintenance checks an atomic flag before locking. `/api/v1/system/routing` and WebUI expose pending rollback recovery, not general VPN health.
- **`subscriptions.go`** — subscription-level rule set management and auto-update scheduling

Key sub-packages:

| Package | Purpose |
|---|---|
| `app/` | `Main` and `RuleSet` interfaces (used for testing and API layer) |
| `api/` | HTTP server (chi, port 8080) and Unix socket; mounts `api/v1` |
| `models/` | Data types: `Group`, `Rule`, `Subscription`, `AppConfig`; `Group`, `Rule`, `Subscription` carry YAML struct tags and custom `UnmarshalYAML` (absent `enable` defaults to `true`) |
| `config/` | YAML-serializable structs for app-level settings only (`App`, `HTTPWeb`, `DNSProxy`, etc.); groups and subscriptions are stored directly as `models.Group`/`models.Subscription` — no separate config types for them |
| `constant/` | Default config values; platform-conditional paths and ignored interfaces via build tags (`entware`, `entware_kn`, `openwrt`) |
| `groups/` | Builds `rulesets.Spec` from a `models.Group` for user-defined groups |
| `subscriptions/` | Fetches, parses, and validates external domain lists; builds subscription rule sets |
| `rulesets/` | `Spec` type — common data carrier for both user groups and subscription groups |
| `utils/dnsMITMProxy/` | UDP/TCP DNS proxy with request/response hooks |
| `utils/netfilterTools/` | iptables chain management, ipset CRUD, port remap (53→3553) |
| `utils/recordsCache/` | In-memory DNS A/AAAA/CNAME cache with TTL cleanup |
| `utils/intID/` | 4-byte ID type used for groups and rules |
| `utils/iptables/` | Low-level iptables wrapper with batched commit |

### DNS flow

1. iptables `nat PREROUTING` redirects port 53 → 3553 (configurable, can be disabled)
2. `dnsMITMProxy` forwards queries to upstream (default `127.0.0.1:53`) and intercepts responses
3. `dnsResponseHook` first removes links that the answer denies (`forgetLinks`): direct AAAA before it is filtered, NXDOMAIN and an empty answer for A. A failed or truncated answer never changes links, but clients without TCP use the addresses of a truncated one. `recordTruncated` therefore learns it like a full one, also for later answers that complete it, and then puts the former links back. A link that only a truncated answer brought does not route a later address of its target; that is intended. Then it calls `handleMessage`, which processes A/AAAA/CNAME and HTTPS/SVCB bindings and address hints
4. Matching IPs are added to the group's ipset with TTL = DNS TTL + `AdditionalTTL` (default 3600s), counted from the arrival of the answer. An edit may delay it, so `limitTTLs` lowers the TTL for the client if the route would end earlier, and an expired answer becomes SERVFAIL. Never record an answer a second time: a newer one may have replaced its CNAME
5. iptables routes packets from the ipset through the group's configured interface

Groups with interface `direct` ("No VPN") get no mark, table, filter or NAT rules: `MT_ROUTE` returns for their sets before both tiers, so matched traffic keeps the router's own routing. Direct and VPN routing of a group use different ipsets (`mt_<id>_d_4`, `mt_<id>_4`), so a leftover rule of one mode never applies to the addresses of the other. Switching a group to or from `direct` prepares the route of the new mode beside the old one (`RuleSet.stale`), which goes later; a failed rollback suspends a direct set by withdrawing its exemption if it has addresses that it should not have. Subscriptions cannot use `direct`. Subscriptions are evaluated first, then Groups set the final routing priority. Preserve this ordering for IPv4/IPv6 and after updates or firewall reconstruction. Rule updates prepare replacement sets before publishing them; interface changes keep a blackhole route during the transition. DNS addresses that match a rule but cannot be installed produce SERVFAIL. Until a failed edit is repaired, `checkRouting` also rejects addresses by subnet, whichever name they belong to. These mechanisms do not cover client DNS that bypasses the proxy or traffic without a matching rule.

Each iptables commit reads the tables, compares and restores. If a command fails, `retry.go` repeats the whole transaction up to three times: a firmware rebuild in between produces the same messages as a wrong rule. Missing tables and permission errors are not retried.

#### Edits and their rollback

At any moment of an edit, its rollback or a recovery, an address takes its old route, its new route or none, also while any operation fails. The rules below follow from that. Tests are named with them; add new kinds of edits there.

- **Commits.** Every commit applies the whole desired state, so that state must stay valid even while an edit fails. Stage a change for both families before the first commit (`Helper.apply`). A link whose removal has started is not `Linked`: tiers skip it, `Disable` continues the removal and `SetInterface` restores all of its rules. Never stage rules for an ipset that may be missing: every later commit would fail (`IPSet.link`).
- **Order of steps.** Every edit and its rollback go through `applyChanges`. Direct exemptions are added first, then VPN sets get their additions from the last set of the tier to the first (`RuleSet.prepare`), then they lose addresses and links from the first to the last, and direct exemptions go last (`RuleSet.finish`). A change made set by set opens a gap to WAN or to another VPN. New links take their place in the tier in the same commit (`PlanRoutingOrder`); if an edit also reorders sets, those with other rules are blackholed until the new order is committed. A rollback takes nothing from VPN sets until a commit has succeeded, and no address that another set still lacks (`routing_gaps.go`). `TestRealRuleSetSyncRollback` interrupts each kind of edit at every commit.
- **Rollback without additions.** The kernel may have run out of memory. From `RuleSet.beginEdit` to `endEdit`, `IPSet.Replace` keeps each former content under a spare name (`_t4`, `_u4` and so on; an edit replaces a set twice at most) and the rollback swaps it back (`recall`, `recallExact`) after adding what DNS has brought in the meantime. If that fails too, the set waits for recovery and keeps those of the first failed edit until it is restored (`releaseFormer`): a retry must not need additions either. An exchange may succeed for one address family only; `FormerIPSet.families` and the deadlines follow each family. For the same reason `finish` only unlinks a route that must go, `endEdit` destroys its ipset, and `createRuleSet` returns to a set that the same reload has removed. A reload is one edit of both lists (`App.reloading`). `TestRealRuleSetSyncUndoWithoutAdditions` refuses additions from each one on, also together with failures of reading and exchanging ipsets. To make single ipset operations fail, use `netfilterTools.FakeIPSetErrors`.
- **Contents.** An edit leaves the very entries of the rules in the kernel (`setRoute.exact`), because others take memory and a permanent rule must not have a temporary entry. Comparing addresses instead (`addresses.include`) only tells how the set routes: use it to decide what must be held or may wait. If the kernel refuses the exact entries, a set that routes the same addresses is accepted, and the next edit of it tries again (`RuleSet.sync`). Clear `setRoute.content` before changing an ipset in several steps: a set that keeps it looks complete, and nothing would remove what a failed step left. `IPSet.Replace` reports whether a failure left the live set intact; such a set stays healthy.
- **DNS answers** get their routes as a whole under `stateMu` (`App.routeAnswer`), so an edit never runs beside them: in the middle of it, the former set of an address may already have given it up while the next one does not have it yet. Answers that no old or new rule concerns (`dnsRules`) do not wait. To hold other sets, an answer starts again with the exclusive lock. A waiting answer is already in the DNS cache. `TestRealRuleSetSyncAnswerBesideEdit` covers this.
- **Lifetimes** are exact deadlines, which `IPSet` takes over from the DNS cache (zero means for good), so compare them without a tolerance. Only the kernel gets seconds: never take a deadline from it, because it rounds and up to version 4.15 lists the last second as permanent. `IPSet` also remembers which single addresses have no deadline, for each content that the kernel has, so that no DNS answer limits them: the rules do not tell, because the kernel may still have other entries. Read the ipset before the DNS cache (`RuleSet.entries`), which learns an answer first.
- **Recovery.** What cannot be restored is recorded and retried for all waiting sets together by `retryRoutingRestores`. Groups and subscriptions have separate retry times, but whenever a set recovers, all others are tried once more: they may have waited for it. Only a failed commit (`ErrCommit`) also makes the event loop repair the firewall and try them once more a second later; any other failure waits for the backoff, because a retry may rebuild large sets. Until it is restored, a set answers DNS with SERVFAIL and uses its own interface only if it has exactly the addresses of its rules (`RuleSet.hold`), except for those that DNS has brought since then; otherwise it is a blackhole, because an address may belong to another VPN. Sets that an edit does not change are neither rebuilt nor suspended, and one that waits for recovery does not fail an edit that is independent of it. While `routingOrderPending` is set, DNS rejects addresses that belong to several sets of a tier; otherwise `checkRouting` reads only the sets that wait for recovery.
- **Gaps.** A set that waits and lacks addresses is a gap, in either tier: they go wherever the other sets send them, or to WAN. So a set must not lose them, now or sooner than before, nor get or release them if the set of the gap has the higher priority. What counts is each single address, not the entry that has it: one in a subnet that the set keeps is not missing, lost or in excess, and a subnet may be split into parts (`addresses.keeper`). The order of the tier must not change either (a waiting subscription does not affect that of groups). `checkEdit` tries to restore the waiting sets before such an edit and rejects it if that fails; a restoration keeps the dependent set waiting as a blackhole (`ruleSetChange.checkGaps`). Healthy sets that an edit does not change keep working even if they have such addresses, except behind a blackhole: `holdBehindGaps` holds them until it is restored. DNS adds none of them to a VPN set that does not have them yet, whichever name was asked (`RuleSet.covers`). Returning the subscriptions after a failed reload is never rejected (`undo`): they wait for recovery instead.
- **New addresses of a waiting set.** `RuleSet.learn` adds what DNS brings to the index of its state (`routingRestoreState.wanted`), so that `checkRouting` does not search the DNS cache for each answer. If the set is a blackhole and the kernel does not keep the address for as long as the rules ask (`RuleSet.lacks`), `holdBehindAddress` at once holds the VPN sets behind it that have the address. Compare deadlines there, not only presence: an entry that the kernel refused to extend expires before the next retry. Such a set is no longer complete (`setRoute.lacking`), even if only the firewall had failed: a retry must add the address before it releases other sets. A healthy VPN set that goes without an address is marked too, whether the kernel refuses it or DNS rejects it, because the set needs that address as soon as an edit makes it a blackhole. A healthy blackhole starts to wait as soon as the kernel refuses an address (`addDNSAddress`), before the answer asks for the exclusive lock, or answers for names without a rule would return the address meanwhile. Any other set only answers that query with SERVFAIL.
- **Leftovers.** Routes that must go but cannot be removed are disarmed by flushing their ipset, but only after the previous ones are back. A link whose removal fails must keep its object (`droppedRuleSets`, `RuleSet.stale`), or its rules and routes stay in the kernel. An ipset without rules is different: it is given up at once, and `DestroyUnusedIPSets` removes a busy one later.

#### Firewall rebuilds

The netfilter.d hook commits both address families independently and asks the event loop to reconcile policy routing about a second later. If a commit fails, the event loop repeats it; other network checks do not read iptables. `Helper.DropUnavailableIPv6` runs before any rule or set is created: if the utility or a table is confirmed missing, the daemon continues with IPv4 only, and `IPSet` neither creates nor fills sets of a family without iptables. Any other ip6tables failure stops the startup, because there is no later check.

On `entware_kn`, `egress_guard.go` adds `MT_GUARD`/`MT_BLOCK` to the firmware's `raw_out` table, which survives NDM firewall rebuilds. Matched packets leave only through the interface of their rule set with its mark; everything else is dropped, except direct sets, replies and the router's own traffic. Guard rules are staged in the same commit as the marks they protect and must be removed before their ipset is destroyed. The guard fails closed after a crash and is optional: without the table, routing works as before. After any other startup failure the event loop repeats `InitEgressGuard`: up to ten failed installs per family, without a limit while the router addresses cannot be read. Other platforms have no such table, so it stays off; integration tests use `mangle POSTROUTING` in its place.

Subscription fetching has a separate shared interface setting, `app.subscriptionFetchInterface`. If that interface fails, fetching retries through the system route. This fallback is intentional and does not change the traffic-routing interface selected inside each group/subscription.

The downloader checks resolved socket destinations before connecting, including redirects: router-owned, loopback and special-service addresses are blocked; separate LAN servers remain supported. Environment HTTP proxies are disabled so they cannot bypass the check. Network errors retain their underlying cause for errors.Is/As but never expose URLs or upstream response text through Error(). Application unit tests replace the downloader (`App.subscriptionFetch`) with a function; public production entry points always use the protected downloader.

HTTP Host validation allows local addresses/localhost and explicitly configured `app.httpWeb.allowedHosts`; custom reverse proxy names must be listed. Unix-socket hooks retain their existing separate access path. Lists are downloaded without any lock; afterwards the result is checked against the current subscription under `subscriptionSyncMu`, which every change of the subscriptions holds. Config reload holds locks in subscriptionSyncMu -> configFileMu -> stateMu order, prepares subscriptions before removing groups, retains all pending DNS rules through nested reconciliation, and publishes the new config snapshot only after success. Startup-only network changes require restart; failed reloads preserve the manual file until a successful reload clears the save guard.

### Rule types

Defined in `models/rule.go`: `domain` (exact), `namespace` (domain + subdomains), `wildcard` (`*`/`?`), `subnet` (IPv4 CIDR), `subnet6` (IPv6 CIDR). Regex rules and their engine were removed in 2.0.0. Enabled unsupported types are rejected before routing/config changes; invalid downloaded lists retain the last working rules.

## Frontend

**Location**: `src/frontend/`  
**Stack**: Svelte 5, TypeScript, Vite, Prettier

Page state lives in `src/modules`: `list-store.svelte.ts` (`ListStore`) holds the logic shared by Groups and Subscriptions (loading, change tracking, debounced search with forced visibility, progressive rendering, selection, reordering, deletion, saving); `groups.svelte.ts` and `subscriptions.svelte.ts` add only page-specific behavior. `CardList.svelte` shows the cards of both pages with their selection and the slots for dragging. Edit the lists only through `store.data`: this proxy of `ChangeTracker` notices every edit, and `tracker.rulesVersion` changes with those that may concern rules. After adding, removing or moving something call `performSearch()`.

```sh
cd src/frontend
npm ci
npm run dev:frontend    # Vite dev server (needs separate backend or mock)
npm run dev:backend     # Deno mock backend (API mock for local UI dev)
npm run build           # production build → dist/
npm run check           # type check of components, tests and config files
npm run format          # Prettier format
npm run format:check    # Prettier check
npm run test:e2e        # Playwright end-to-end tests
npm run test:unit       # Deno unit tests
```

For local development, run both `dev:backend` (Deno mock at `dev/backend-mock.ts`) and `dev:frontend` in separate terminals.

Built frontend is placed into the package at `usr/share/magitrickle/skins/default/` and served by the HTTP server. The active skin is set by `HTTPWeb.Skin` config (default: `"default"`).

## Configuration

Runtime config is YAML; platform-specific default paths are in `constant/path_*.go`. Default values are in `constant/constant.go`:
- DNS proxy listens on `[::]`:3553, upstream `127.0.0.1:53`
- HTTP WebUI at `[::]`:8080
- iptables chain prefix `MT_`, ipset prefix `mt_`
- Default monitored interface: `br0`

`constant.ConfigVersion` is the YAML schema version (`0.7.0`), separate from the release version. Keep compatibility with original `0.x` configs and calendar-version configs from early WeirdTrickle releases. Do not set `configVersion` to the number in `VERSION`.

On Entware, settings are in `/opt/var/lib/magitrickle/config.yaml`. The package must not contain this file: opkg swaps packaged config files during an upgrade, which loses settings when interrupted. It ships a template in `usr/share/magitrickle/`, which `postinst` copies only if there are no settings yet. Packages up to 2.6.2 contained the file: `preinst` stops opkg from deleting it as obsolete, and `install.sh` and `postinst` handle the copy `config.yaml-opkg.backup`, which opkg makes of it. The installer backs up existing settings/state under `/opt/var/backups/magitrickle/` before replacing the package. Updates use `weirdtrickle-update`; `magitrickle-update` is a compatibility alias. Calendar releases require one invocation of the current installer to migrate to three-part versions.

## CI

GitHub Actions (`.github/workflows/build.yml`) checks `develop`, `codex/**`, pull requests and `v*` tags. Tests include Go/race/vet, generated Swagger consistency, vulnerability scans, real IPv4/IPv6 routing in isolated Linux network namespaces, installer checks, and frontend unit/browser tests. The separate `check.yml` also checks pull requests.

Automatic builds produce the seven Entware configurations under `config/entware/`. OpenWrt is optional: run `workflow_dispatch` with `platforms: all` to build `config/*/*.config`. These CI checks do not establish acceptance on a physical Keenetic/Netcraze router. Never run the namespace firewall tests against a live router's main network namespace.

## Versions and releases

`VERSION` is the source of the `MAJOR.MINOR.PATCH` release number used in the backend, WebUI and package; `-1` is the package revision. Local and branch builds use the same number without an automatic dev marker. `make PKG_VERSION_PRERELEASE=1` enables the existing WebUI dev indicator manually; it does not change backend/package versions. The updater cannot distinguish such builds from a published release with the same number and package identity.

For a release, update `VERSION`, move the pending changes from `## [Unreleased]` into a dated `## [X.Y.Z]` section in `CHANGELOG.md`, validate and merge the changes into `develop`, then push the matching unused tag `vX.Y.Z`. `scripts/release_version.py` rejects invalid/mismatched tags and missing, empty or duplicate release-note sections. `--notes` extracts that release's notes. Only tags publish releases, after all tests and packages succeed; existing published assets are immutable. Ordinary branch/PR builds do not publish releases.

## API documentation and support

`README.md` (Russian) stays short: what the project does, installation, updates, rule types, main settings and limits. Put detailed behaviour in `docs/details.md`, and build and release steps in `docs/development.md`. The heading `Установка: Keenetic / Netcraze / Entware` is linked from published release notes, so keep it unchanged.

API annotations are in `src/backend/api/`; the general metadata is in `api/doc.go`. `make swagger` regenerates `docs/swagger.yaml` from them without changing runtime dependencies. CI regenerates it and rejects a diff. API version `1.0` denotes the v1 contract, not the application release or config schema.

Report WeirdTrickle issues at https://github.com/WeirdPhrog/WeirdTrickle/issues. Keep upstream MagiTrickle links clearly labelled as the original project in README and the visible About dialog.
