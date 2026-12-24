# Ycash lightwalletd

[![yellowback-tests](https://github.com/boyfromcave/lightwalletd/actions/workflows/yellowback-tests.yml/badge.svg?branch=upgrade/vault)](https://github.com/boyfromcave/lightwalletd/actions/workflows/yellowback-tests.yml)

lightwalletd is a backend service that gives light wallets a bandwidth-efficient, Sapling-era
interface to the Ycash blockchain: compact blocks, transparent-address lookups, transaction
broadcast. This tree is the Ycash lineage — [zcash/lightwalletd](https://github.com/zcash/lightwalletd)
0.4.6 with the Ycash transparent-address regex (`s…`), as maintained at
[yodl/lightwalletd](https://github.com/yodl/lightwalletd) — plus one addition, described next.

## Ycash vaults and Yellowback on this branch

This fork is the light-wallet server of the
[Ycash vaults and Yellowback](https://github.com/boyfromcave/yellowback) project: a proposed Ycash
network upgrade that adds **post-quantum vaults** (YEC locked under rules every node checks,
released only with the approval of a bonded **signer set**), with **Ycash Yellowback (YED)**, a
dollar backed by YEC in vaults (`1 YED = $1`), as the first application.

> **Status: beta.** No activation height is set on mainnet, the upgrade has not been adopted by
> the Ycash Foundation, and there is no external audit. It runs on regtest, on a one-laptop devnet
> and on the project's fast testnet (testnet-yb-fast) at `fastnet-lightwallet.ycash.team`. The
> vault upgrade is active there but no YED attestor set is configured, so the node serves no
> `yed_*` and that server offers compact blocks and YEC only, without the Yellowback service.

- **What the server adds:** with `--yellowback`, a second gRPC service, `YellowbackStreamer`
  ([walletrpc/yellowback.proto](walletrpc/yellowback.proto)). Its 24 methods only *read*: YED
  prices, balances, vaults and claims, attestations and the attestor set (bond minimum, seats,
  evicted members), the fee parameters, the consensus branch ID a wallet must sign for, and the
  vaults and signer sets of the upgrade. Each is a thin proxy of one read-only node RPC. The one
  write is the stock `SendTransaction`. Compact blocks and the standard `CompactTxStreamer`
  service are unchanged, and without the flag the binary behaves exactly like upstream. Clients:
  the YEW mobile wallet and the x402 agent.
- **Post-quantum:** vault owners are SLH-DSA keys and YED holders Falcon-512 keys, so a vault row
  carries the owner's scheme and key hash, and YED addresses come in two lengths: 35 characters
  (ordinary) and 53 (post-quantum). Mainnet YED addresses start `yb…`, testnet `yt…`, regtest
  `yr…`; a post-quantum one names its scheme in the prefix (`ybf…` Falcon, `ybs…` SLH-DSA; `ytf…`/`yts…`,
  `yrf…`/`yrs…`). `GetAddressTokens` takes both, and so do the transparent-address calls: they also take
  plain-YEC post-quantum addresses (`sqf…`/`sqs…`, testnet `tqf…`/`tqs…`, regtest `rqf…`/`rqs…`) and
  answer for a post-quantum YED address under its `sq…` form. From beta7 the transparent-address calls also
  take Bonsai (`sqb…`, testnet `tqb…`, regtest `rqb…`) and Falcon multisig (`sqk…`/`tqk…`/`rqk…`) addresses,
  which hold YEC only: `GetAddressTokens` refuses them, and a node that does not know such an address (an
  older one, another network, a network without a Bonsai height) makes the call fail with
  `InvalidArgument` "Invalid address". The pre-D-9 post-quantum form (`sq4…`,
  `yb5…`: two version bytes and a scheme byte) is refused.
  `GetTaddressTxids` and `GetAddressUtxos` answers carry the gRPC trailer `address-index-height`, the block up
  to which they are complete: this server's tip when the question came. It is exact with one node behind the
  server; with several, a node behind the others can answer from fewer blocks.
- **Fees:** the service publishes the node's fee parameters: the protocol fee in dollars of the
  debt, and the network fee in dollars per KB at the attested price, which is what a light wallet
  uses to price a post-quantum or Yellowback transaction by size. `SendTransaction` resubmits a
  correctly priced Yellowback transaction that the node refuses only for exceeding `-maxtxfee`,
  up to the node's `-yellowbackmaxtxfee` ceiling (default 10 YEC).
- **Node it needs:** a `ycashd` of the vault upgrade, ycashd 6.22.0-beta2 or later from
  [ycash6](https://github.com/boyfromcave/ycash6) or the `upgrade/vault` branch of
  [ycash-dd](https://github.com/boyfromcave/ycash-dd), started with `-txindex -insightexplorer
  -experimentalfeatures` (*Running against ycashd*). For the Yellowback service the node must
  speak Yellowback `rpcversion` **9** (beta2) to **15** (beta7) and serve `yed_*`, which it does
  only where the vault upgrade is active and the network's YED attestor set is configured. Against
  any other node the service simply does not start, and the server serves the stock surface.
- **Try it:** with a built ycash-dd checkout beside this one (or `YCASH_DD=<path>`),
  `scripts/devnet-test.sh --up --down` brings up the node's local test network, starts this server
  against it and runs the regtest suite (`--help` lists the options; the Python it needs is in
  the script header). [docs/yellowback.md](docs/yellowback.md) has the operator and developer notes.

# Security disclaimer

From the upstream project, and as true here: lightwalletd is under active development, some
features are more stable than others. The code has not been subjected to a thorough review by an
external auditor. Developers should familiarize themselves with the
[wallet app threat model](https://zcash.readthedocs.io/en/latest/rtd_pages/wallet_threat_model.html),
since it contains important information about the security and privacy limitations of light
wallets that use lightwalletd. The Yellowback service has had an internal review, not an
external audit.

# Building

[Go](https://go.dev/dl/) 1.26 or later (CI builds with 1.26.12; `go.mod`: `go 1.26.0`,
`toolchain go1.26.12`). Dependencies are vendored, so no module download is needed:

```
make                                   # go build with version ldflags → ./lightwalletd
CGO_ENABLED=0 go build -mod=vendor .   # the same build, static, as CI and the Dockerfile do it
```

`lightwalletd --help` lists every flag. The gRPC interface is documented in
[docs/rtd/index.html](docs/rtd/index.html), generated from the four `walletrpc/*.proto` files by
`make doc` (needs Docker; it runs the `pseudomuto/protoc-gen-doc` image). Regenerate it when a
proto changes.

# Running against ycashd

The node is `ycashd` (Ycash 4.5.0 or later; for the Yellowback service, a vault-upgrade build as
above). Its `ycash.conf` must contain:

```
txindex=1
insightexplorer=1
experimentalfeatures=1   # required by insightexplorer; nothing Yellowback-related
rpcuser=…
rpcpassword=…
rpcport=8832          # 18832 on testnet and regtest
```

`txindex` and `insightexplorer` take effect only after a one-time `ycashd -reindex` on an existing
datadir (hours, and more disk). lightwalletd has no RPC-cookie support, so `rpcuser`/`rpcpassword`
are required. Without `rpcport` the server assumes Ycash's defaults, 8832 on mainnet and 18832 on
testnet and regtest. The node is reached with `getinfo`, `getblockchaininfo`,
`getblock`, `getrawtransaction`, `getrawmempool`, `getaddresstxids`, `getaddressbalance`,
`getaddressutxos`, `sendrawtransaction`, `z_gettreestate`, and, with `--yellowback`,
`yed_getinfo`, the read-only `yed_*` methods listed in `common.YedMethods` and the vault
primitive's read-only `vault_getinfo`, `set_list`, `set_getinfo`, `vault_list` (`common.VaultMethods`).

Credentials come from the conf file or from flags:

```
./lightwalletd --zcash-conf-path /path/to/ycash.conf --data-dir /var/lib/lightwalletd --yellowback
./lightwalletd --rpchost 127.0.0.1 --rpcport 18832 --rpcuser … --rpcpassword … …   # the four flags bypass the file
```

The flag is still called `--zcash-conf-path`; it is inherited and the file it reads is ycashd's.
Prefer it on a real deployment — a password on the command line is visible to every local user.
If you restart the node on a different network, restart lightwalletd too.

**Yellowback.** `--yellowback` (or `YELLOWBACK=1`, or `yellowback: true` in the config file).
At startup the server asks the node for `yed_getinfo` and registers the service only when the node
speaks Yellowback `rpcversion` 9 to 15 (9: the scheme-visible post-quantum prefixes, D-9, ycash-dd and ycash6
6.22.x from that change on; 10: beta3, whose additions this server needs none of; 11: beta4, tag v2 with a
post-quantum payout key, passed through as `payoutScheme`; 12 and 13: Yugen; 14: PQREADY; 15: beta7, the
Bonsai and multisig addresses; an rpcversion 8 node is refused, and so is a 16 it does not know yet; a node without the `yed_*` commands answers "Method not
found": no service, no error); the log says `Yellowback service started (node rpcversion 11, network …)` or
why not. Two operator flags
belong to it: `--yellowback-max-inflight N` (node calls in flight at once, default 16) and
`--trusted-proxy-cidr NET` (repeatable; the per-peer rate limiter believes `x-real-ip` /
`x-forwarded-for` only from these networks — set it when, and only when, a reverse proxy sets
them). Upgrade order: node first, then the server binary, then the flag.

**TLS.** Clients expect TLS: pass `--tls-cert` and `--tls-key`. Use a certificate from a real CA
with a modern signature algorithm; wallets reject self-signed certificates unless they were given
them out of band. A free option is Let's Encrypt (`certbot certonly --standalone -d your.host`),
passing the resulting `fullchain.pem`/`privkey.pem`. `--no-tls-very-insecure` is for regtest and
for a reverse proxy that terminates TLS in front of a loopback bind; never for a public port.
`--gen-cert-very-insecure` makes a throwaway self-signed certificate for the same cases.

**Block cache.** lightwalletd caches every block from Sapling activation to the tip under
`--data-dir` (default `/var/lib/lightwalletd`). The first fill takes a while on mainnet; the server
answers meanwhile. It checks the files at startup, logs `CORRUPTION` and re-downloads from that
height if they are damaged. `--redownload` discards the cache.

**Backends: archive, not pruned.** Run the node behind lightwalletd as an archive node: ycashd
without `-prune` (the vault releases refuse it anyway), kogany (`koganyd`) in its default
`storage_mode = "archive"`. lightwalletd reads every block from Sapling activation with `getblock`
(the cache fill above, and again after `--redownload` or a damaged cache), a wallet's old transaction
with `getrawtransaction` (`GetTransaction`), and the transparent views with the `getaddress*` calls. A
pruned node keeps raw transactions for a window of recent blocks only (Zakura's Pruned mode: at
least 10,000 blocks below its finalized tip on mainnet, so roughly the last 11,000), and a pruned
kogany that synced with checkpoints also stops maintaining the address index. Behind a pruned
kogany, a server whose cache was filled before the node pruned keeps serving that cache, but a
server started from scratch, or after an outage longer than the window, cannot fill it: kogany
answers `getblock` below its `pruneheight` with ycashd's `Block not available (pruned data)`
(-32603), `GetBlock`/`GetBlockRange` return that error, and the ingestor gives up and exits (about
100 s of retries) rather than waiting forever; `GetTransaction` of a pruned transaction fails.
`getblockchaininfo` says `"pruned": true` and the `pruneheight` on such a node. The kogany leg
proves this on regtest: `scripts/kogany-leg.sh --pruned` (report-only). Workspace decision 7 of the
pruning assessment: lightwalletd backends stay archive.

Other flags: `--grpc-bind-addr` (default `127.0.0.1:9067`), `--http-bind-addr` (`127.0.0.1:9068`),
`--log-file` (`./server.log`; `/dev/stdout` for a supervisor), `--log-level` (logrus 1–7),
`--config lightwalletd.yml` ([lightwalletd-example.yml](lightwalletd-example.yml) names every key).

# Docker

`make docker_img` builds `ycash/lightwalletd:local` from this tree (static Go build in
`golang:1.26.12-alpine`, `alpine:3.22` runtime, unprivileged uid 2002, cache at
`/var/lib/lightwalletd`). `docker-compose.yml` runs that one service against a `ycashd` you run
elsewhere — there is no public Ycash node image — configured by `.env` (copy
[.env.example](.env.example)): `YCASHD_RPC_HOST/PORT/USER/PASSWORD` or a mounted `ycash.conf`,
`LWD_YELLOWBACK=1`, a mounted certificate or `LWD_INSECURE=1`, ports bound to 127.0.0.1.
[docs/docker.md](docs/docker.md) has the details and the verification.

# Testing

```
go build -mod=vendor ./... && go vet -mod=vendor ./cmd/... ./common/... ./frontend/... ./walletrpc/...
go test -mod=vendor ./cmd/... ./common/... ./parser/... ./walletrpc/...
go test -mod=vendor -count=1 -timeout 120s -run 'Unary|Streaming|Params|NodeErrors|InputValidation|AllowList|Probe|YedTo|TaddrOf|RateLimit|CallYed|ListVaults|TipAnswers|ConfDefaultPorts|NewZRPCFromConf|ChainInfo|Vault|PQ|ContractFields|FeeQueries|SendHighFee' ./frontend/
scripts/check-generated.sh         # the committed .pb.go files match the protos (pinned generators)
```

The baseline's own `frontend` tests fail and hang at the `187a267` pin (the Ycash address regex
invalidated upstream's test data, [docs/yellowback.md](docs/yellowback.md) "Known baseline
defects"); CI runs the Yellowback frontend tests by name and every other package in full.
Against a real node: the regtest devnet of the Yellowback node repository
(`ycash-dd/contrib/yellowback/devnet/yellowback-devnet`) and `scripts/devnet-test.sh`, which
proves byte-equality of every compact block with the baseline binary and a mint seen through the
server — see [docs/yellowback.md](docs/yellowback.md). Never test against mainnet.
[docs/darksidewalletd.md](docs/darksidewalletd.md) describes the mock-node mode for client
integration tests. CI is [.github/workflows/yellowback-tests.yml](.github/workflows/yellowback-tests.yml):
build, vet, gofmt, the tests above, the generated-code check, and a `docker build` of the image.
[.github/workflows/go-vendor.yml](.github/workflows/go-vendor.yml) checks that `vendor/` is exactly
`go mod vendor` output and passes `go mod verify`; the security checks are under "Security CI".

# Pull requests

Keep Go code `gofmt`-formatted; a pre-commit hook that refuses unformatted files:

```
#!/bin/sh
modified_go_files=$(git diff --cached --name-only -- '*.go')
if test "$modified_go_files"; then
    need_formatting=$(gofmt -l $modified_go_files)
    if test "$need_formatting"; then
        echo "files need formatting (then don't forget to git add):"
        echo gofmt -w $need_formatting
        exit 1
    fi
fi
```

(`chmod +x .git/hooks/pre-commit`.) Changes under `walletrpc/` must keep the three baseline
protos and their generated code at zero delta; the Yellowback contract lives in
`walletrpc/yellowback.proto`.

# License

MIT, see [COPYING](COPYING) and [LICENSE](LICENSE): Copyright (c) 2019 Electric Coin Company,
(c) 2020 The Zcash developers, (c) 2026 The Ycash developers.
