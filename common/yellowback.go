// Copyright (c) 2026 The Ycash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

// Yellowback (YED) support: the node-side half of the YellowbackStreamer service
// (docs/plans/yellowback-lightwalletd-plan.md section 4.2, re-ported onto zcash/lightwalletd 0.4.6 in section 10).
//
// This file is the ONLY way a yed_* RPC is reached from this server. CallYed consults an
// allow-list of node-context methods, read-only but for yed_addattestation (beta4 item 3d: the
// light attestor's SubmitAttestation, guarded in frontend/yellowback_attest.go, adds a statement
// to the node's attestation pool); anything else — every wallet RPC, the miner-local
// yed_setquote, the wallet-signing yed_signattestation — is unreachable by construction.
// ProbeYellowback runs once at startup and decides whether the service is registered at all
// (plan D-L-5).
package common

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ServerVersion is reported by GetYellowbackInfo.serverVersion. LightdInfo.version (the old
// service) keeps the baseline's "0.1-yec-lightwalletd" string untouched.
const ServerVersion = "0.2-yec-lightwalletd"

// KnownRPCVersion is the node contract this server was written against
// (ycash-dd/doc/yellowback-rpc-contract.json "rpcversion"). 5 is the vault network upgrade
// (docs/plans/yellowback-upgrade-plan.md section 15.10): YED is a consensus module, the yed_*
// commands exist exactly where the upgrade and a YED attestor set are configured, and the
// activation/enforcement fields are gone. 6 is the in-term claims line (upgrade/vault-in-term,
// docs/plans/yellowback-in-term-claims-plan.md section 4.1): yed_listclaimable lists every ACTIVE
// vault whose claim branch is open with claimable true/false (the shape change behind the bump),
// yed_getinfo.params carries inTermClaims, claimThresholdBps and earlyRedeemFeeBps. 7 is the
// post-quantum line (upgrade/quantum-vaults, docs/plans/yellowback-quantum-spec.md section 6.2):
// every vault owner is a post-quantum key, so ownerPubKey/ownerKeyId (yed_getvault, yed_listvaults,
// yed_decodepayload) and vault_list's ownerkey are gone, replaced by ownerScheme/ownerHash and
// owner/ownerscheme; vault_list's owner filter is a pqkeyid; a MINT payload is version 4;
// yed_getinfo.params carries pq and attest.mintPayloadVersion. The match stays exact: a rpcversion
// 5 node's rows would read as claimable=false, which is not what it meant, and a rpcversion 6
// node's owner fields would be dropped silently by this proto (their numbers are reserved) while
// its owner filter takes a 02/03 public key, the same 66 hex digits as a pqkeyid. 8 is the fee
// structure (D-Q-23/24/25). 9 is decision D-9 (quantum spec section 4.1): a post-quantum address
// carries its scheme in a 3-byte version (sqf…/sqs…, ybf…/ybs…; frontend/yellowback_addr.go), so
// every PQ address a rpcversion 8 node prints or takes is one this server refuses, and
// yed_getinfo.params.pqAddressVersion and params.pq.plainAddressVersion are objects keyed by scheme.
// The nodes that speak 9: ycash-dd and ycash6 (6.22.x) from the D-9 change (ycash-dd #166, ycash6 #95).
// 10 is beta3 (docs/plans/beta3/beta3-plan.md R-1, decision B3-D5): getcoinbasetemplatefor,
// getblockchaininfo.transparentPools, input addresses for post-quantum spends, the gettransaction
// fee and the -ydf default. Every one of those is additive to what this server proxies or reads, so
// 10 is accepted and 9 still is: the step is the first one that is not exact, MinRPCVersion..KnownRPCVersion.
// 11 is beta4 (docs/plans/beta4/rpc-contract-delta.md section 4.14, decisions D-8/D-10): tag v2, a
// post-quantum payout key. yed_gettag and yed_getprice.tag gain payoutScheme ("p2pkh",
// "fn-dsa-512", "slh-dsa-sha2-128s") and version is 2 for a post-quantum key; every payee and
// payout address field may hold a plain post-quantum address (sqf…/sqs…, tqf…/tqs…, rqf…/rqs…).
// This server passes those strings through unchanged and validates none of them, so 11 is
// additive here too and 9 and 10 stay accepted.
// 12 is the Yugen line (yugen_getinfo, new tx version group 0x59474e47); no yed_* shape change.
// 13 is the Yugen free-movement release: yugen_getinfo gains pool_cap_zat and pool_cap_next_zat,
// getcoinbasetemplatefor gains yugenrun and yugenwithheld (fund no longer includes the record run).
// This server reads none of those, so 12 and 13 are both accepted.
// 14 is PQREADY (ycash6 doc/pqready.md): the upgrade slot before Vault (branch id 50515231, "PQReady"
// in getblockchaininfo.upgrades) and its coinbase rule (getblocktemplate.pqcoinbase,
// getcoinbasetemplatefor.pqcoinbase); no yed_*, vault_* or set_* shape change. GetChainInfo passes
// every upgrade the node lists and consensus.nextblock through, so 14 is additive here too.
// 15 is beta7: getblockchaininfo.pqfeatures, and Bonsai and Falcon multisig addresses in the address
// index RPCs and in scriptPubKey.addresses (frontend/yellowback_addr.go). No yed_*, vault_* or set_*
// shape change, and compact blocks and the transaction parser are untouched: the later inputs of a
// shared signature have an empty scriptSig, which parses like any other. 14 stays accepted.
const KnownRPCVersion = 15

// MinRPCVersion is the oldest contract this server still serves (9: an 8 node prints pre-D-9
// post-quantum addresses this server refuses).
const MinRPCVersion = 9

// RPCVersionAccepted says whether this server serves a node speaking rpcversion v.
func RPCVersionAccepted(v int64) bool {
	return v >= MinRPCVersion && v <= KnownRPCVersion
}

// YedMethods is the allow-list: every node RPC the service may call, and nothing else.
// The offline test asserts this set against the contract: every yed_* method there is either
// here or in NotOffered, so a new node RPC cannot be forgotten silently.
var YedMethods = map[string]bool{
	"yed_getinfo":                true,
	"yed_getprice":               true,
	"yed_getstats":               true,
	"yed_getactivation":          true,
	"yed_gettxinfo":              true,
	"yed_validaterawtransaction": true,
	"yed_decodepayload":          true,
	"yed_getvault":               true,
	"yed_listvaults":             true,
	"yed_listclaimable":          true,
	"yed_getnotice":              true,
	"yed_estimatecollateral":     true,
	"yed_estimatefee":            true,
	"yed_getfeepayee":            true,
	"yed_buildbundle":            true,
	"yed_getselection":           true,
	"yed_getattestations":        true,
	"yed_listattestors":          true,
	"yed_listtokens":             true,
	// beta4 item 3d (B-T1), the light attestor: yed_gettag backs GetTag; yed_addattestation backs
	// SubmitAttestation, the service's one writing call (the node's in-memory attestation pool,
	// never a transaction or a wallet), reached only behind its guards (frontend/yellowback_attest.go).
	"yed_gettag":         true,
	"yed_addattestation": true,
}

// StockMethods is the second, separate allow-list: the stock (non-yed_*) node RPCs the service may
// call through CallYed — read-only, node-context. getblockchaininfo backs GetChainInfo
// (consensus.nextblock, which the frozen GetLightdInfo cannot carry; x402 X-F71); gettxout and
// getrawmempool back GetTxOut and GetMempoolTxids, the light attestor's cancel watcher reads
// (beta4 item 3d, B-T1).
// It is kept apart from YedMethods so the contract test's meaning ("every yed_* RPC is either
// offered or declined") is unchanged.
var StockMethods = map[string]bool{
	"getblockchaininfo": true,
	"gettxout":          true,
	"getrawmempool":     true,
}

// VaultMethods is the third allow-list: the vault primitive's read-only, node-context RPCs
// (docs/plans/yellowback-upgrade-plan.md section 15.8; ycash-dd/doc/vault-rpc.md, copied to
// testdata/vault/vault-rpc.md). YED runs on the primitive from rpcversion 5, so a light client
// sees its attestor set and claim intents here. vault_list's "mine" filter is wallet context
// and is never sent; the node's "wallet" result fields are never carried.
var VaultMethods = map[string]bool{
	"vault_getinfo": true,
	"set_list":      true,
	"set_getinfo":   true,
	"vault_list":    true,
}

// NotOfferedVault is NotOffered for the primitive's RPCs: every set_* / vault_* command of
// vault-rpc.md is in VaultMethods or here (TestVaultAllowListCoversDoc).
var NotOfferedVault = map[string]string{
	"vault_decodescript":     "clients parse the fixed templates locally (upgrade plan section 15.3)",
	"set_create":             "wallet",
	"set_join":               "wallet",
	"set_heartbeat":          "wallet",
	"set_leave":              "wallet (a member's own SET_REMOVE, the bond exit delay)",
	"set_buildact":           "wallet",
	"set_signact":            "wallet",
	"set_sendact":            "wallet",
	"set_equivocation":       "wallet",
	"vault_lock":             "wallet",
	"vault_getnewowner":      "wallet (a new post-quantum key of the node's wallet, rpcversion 7)",
	"vault_buildunlock":      "wallet",
	"set_signunlock":         "wallet",
	"vault_buildcancel":      "wallet",
	"set_signcancel":         "wallet",
	"vault_send":             "wallet",
	"vault_release":          "wallet",
	"vault_ownerspend":       "wallet",
	"vault_app":              "wallet",
	"vault_refee":            "wallet (re-funds an UNLOCK or CANCEL spend from the node's coins, 01/V-2)",
	"set_listsigned":         "wallet (the member keys' sign-once records, 07/F-5)",
	"set_importsigned":       "wallet (sign-once records, 07/F-5)",
	"set_acknowledgerestore": "wallet (the sign-once restore marker, 07/F-5)",
}

// NotOffered lists the contract's other node-context RPCs and why the service does not proxy
// them; wallet-context RPCs need the node's keys and are never candidates. Adding a method to
// the service means moving it from here to YedMethods, a proto change and a row in the plan.
var NotOffered = map[string]string{
	"yed_getstatehash":       "test and operator tooling",
	"yed_gethistory":         "test and operator tooling (the model rebuild)",
	"yed_getblockverdict":    "operator tooling",
	"yed_listminers":         "operator tooling",
	"yed_setquote":           "miner-local state",
	"yed_signattestation":    "RPC-auth only; signs with a wallet key",
	"yed_getnewaddress":      "wallet",
	"yed_listaddresses":      "wallet",
	"yed_verifyindex":        "operator audit",
	"yed_validateaddress":    "wallet context in the node; clients decode addresses locally (plan section 5)",
	"yed_getbalance":         "wallet",
	"yed_listunspent":        "wallet; GetAddressTokens (Phase L2) is the node-context answer",
	"yed_mint":               "wallet",
	"yed_send":               "wallet",
	"yed_sendmany":           "wallet",
	"yed_redeem":             "wallet",
	"yed_claim":              "wallet",
	"yed_claimnotice":        "wallet",
	"yed_sweepcarriers":      "wallet",
	"yed_registerattestor":   "wallet",
	"yed_withdrawbond":       "wallet",
	"yed_revive":             "wallet",
	"yed_reportequivocation": "wallet",
	"yed_listpositions":      "wallet",
	"yed_listtransactions":   "wallet",
	"yed_lockcoins":          "wallet",
	"yed_unlockcoin":         "wallet",
	"yed_estimatesend":       "wallet",
	"yed_buildcancel":        "wallet; builds and funds the attestor cancel of a claim (Hawkeye / the set sidecar)",
	"yed_signcancelcosign":   "wallet; a set member signs a cancel co-signature with its member key (cancel limit, CAN-2)",
	"yed_estimateredeem":     "wallet (vault-not-owned, insufficient-yed); a light client computes the early-redeem fee from params.earlyRedeemFeeBps",
}

// The node is reached through the package's RawRequest function variable (common.go), which
// main assigns from the btcd client and tests replace with a stub — this tree's own pattern
// (common_test.go, frontend_test.go, darkside.go).

// YellowbackCapability is what ProbeYellowback learned about the node.
type YellowbackCapability struct {
	Enabled    bool   // the node serves yed_getinfo (rpcversion 5: the vault upgrade and a YED attestor set are configured)
	RPCVersion int64  // yed_getinfo.rpcversion
	Network    string // yed_getinfo.network
}

// rpcMethodNotFound is JSON-RPC's "Method not found" (RPC_METHOD_NOT_FOUND), which btcd's
// rpcclient renders as "-32601: ...".
const rpcMethodNotFound = "-32601"

// ProbeYellowback asks the node whether Yellowback is live and which contract it speaks.
// rpcversion 5 retired the "yellowback" experimental feature (upgrade plan finding (31)): the node
// registers the yed_* commands exactly when the vault upgrade and a YED attestor set are
// configured, so the probe is yed_getinfo itself. A node without them (Method not found) yields
// Enabled=false and no error; any other failure or an unknown rpcversion is an error. The caller
// registers the service only on (Enabled && err == nil).
func ProbeYellowback() (YellowbackCapability, error) {
	var capability YellowbackCapability
	raw, err := RawRequest("yed_getinfo", nil)
	if err != nil {
		if parts := strings.SplitN(err.Error(), ":", 2); len(parts) == 2 && strings.TrimSpace(parts[0]) == rpcMethodNotFound {
			return capability, nil
		}
		return capability, fmt.Errorf("yed_getinfo: %v", err)
	}
	capability.Enabled = true
	var info struct {
		RPCVersion int64  `json:"rpcversion"`
		Network    string `json:"network"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return capability, fmt.Errorf("yed_getinfo: unexpected result")
	}
	capability.RPCVersion, capability.Network = info.RPCVersion, info.Network
	if !RPCVersionAccepted(info.RPCVersion) {
		return capability, fmt.Errorf("node speaks yed rpcversion %d, this server knows %d to %d", info.RPCVersion, MinRPCVersion, KnownRPCVersion)
	}
	return capability, nil
}

// Bounds on the node work this server has in flight (audit E-3, E-4). The node serves RPC on a
// small fixed thread pool shared with this server's own getblock / sendrawtransaction traffic,
// so at most YedMaxInFlight yed_* calls run at once (--yellowback-max-inflight); a call that
// cannot get a slot within yedQueueWait is RESOURCE_EXHAUSTED. Each call also carries a
// deadline: RawRequest (btcd's rpcclient) cannot be cancelled, so the goroutine that made it
// runs on and frees its slot when the node answers, but the client stops waiting at
// YedCallTimeout, or as soon as it departs.
const (
	DefaultYedMaxInFlight = 16
	YedCallTimeout        = 15 * time.Second
	yedQueueWait          = 2 * time.Second
)

var yedInFlight = make(chan struct{}, DefaultYedMaxInFlight)

// SetYedMaxInFlight sizes the semaphore; called once at startup, before any request. n <= 0
// disables the bound.
func SetYedMaxInFlight(n int) {
	if n <= 0 {
		yedInFlight = nil
		return
	}
	yedInFlight = make(chan struct{}, n)
}

// YedInFlightCap reports the bound (for the probe tool and tests); 0 when disabled.
func YedInFlightCap() int { return cap(yedInFlight) }

func ctxStatus(ctx context.Context, method string) error {
	if ctx.Err() == context.DeadlineExceeded {
		return status.Errorf(codes.DeadlineExceeded, "%s: the node did not answer within %s", method, YedCallTimeout)
	}
	return status.Errorf(codes.Canceled, "%s: %v", method, ctx.Err())
}

// CallYed forwards one allow-listed RPC (YedMethods, StockMethods or VaultMethods). params are already-encoded JSON values.
// A YedCacheable method's successful answer is remembered per (method, params, tip) and served
// again without a node call while the tip stands (yedcache.go); the result is the caller's to
// read, not to modify.
// Errors are gRPC statuses (plan section 3.3): a node RPC error is FAILED_PRECONDITION carrying
// the node's message verbatim (the contract's error identifiers are its first word); a
// transport failure is UNAVAILABLE; a method outside the allow-list is INTERNAL, because that
// is a programming error in this server, never a client's doing. ctx bounds the wait (the
// handler's context plus YedCallTimeout): DEADLINE_EXCEEDED or CANCELED when it ends first,
// RESOURCE_EXHAUSTED when every in-flight slot stays busy for yedQueueWait.
func CallYed(ctx context.Context, method string, params ...json.RawMessage) (json.RawMessage, error) {
	if !YedMethods[method] && !StockMethods[method] && !VaultMethods[method] {
		return nil, status.Errorf(codes.Internal, "%s is not an allow-listed Yellowback RPC", method)
	}
	// The read cache (yedcache.go): a cacheable method at a known tip is answered from memory
	// when the node already answered the same question at this tip; a miss or a bypass goes on.
	key := yedCacheKey(method, params)
	if raw, ok := yedCacheLookup(method, key); ok {
		return raw, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, YedCallTimeout)
	defer cancel()
	sem := yedInFlight
	if sem != nil {
		queue := time.NewTimer(yedQueueWait)
		defer queue.Stop()
		select {
		case sem <- struct{}{}:
		case <-queue.C:
			return nil, status.Errorf(codes.ResourceExhausted, "%s: the node is busy (%d Yellowback calls in flight)", method, cap(sem))
		case <-ctx.Done():
			return nil, ctxStatus(ctx, method)
		}
	}
	type result struct {
		raw json.RawMessage
		err error
	}
	done := make(chan result, 1)
	go func() {
		raw, err := RawRequest(method, params)
		if sem != nil {
			<-sem
		}
		done <- result{raw, err}
	}()
	var raw json.RawMessage
	var err error
	select {
	case r := <-done:
		raw, err = r.raw, r.err
	case <-ctx.Done():
		return nil, ctxStatus(ctx, method)
	}
	if err == nil {
		yedCacheRemember(key, raw)
		return raw, nil
	}
	// btcd's rpcclient renders a JSON-RPC error as "code: message" (btcjson.RPCError.Error);
	// nothing outside vendor/ imports btcjson in this tree, and neither does this.
	if parts := strings.SplitN(err.Error(), ":", 2); len(parts) == 2 {
		if _, convErr := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 32); convErr == nil {
			return nil, status.Error(codes.FailedPrecondition, strings.TrimSpace(parts[1]))
		}
	}
	return nil, status.Errorf(codes.Unavailable, "node: %v", err)
}

// JSON helpers for building params: the node's RPCs take strings for hex/txid/address and
// numbers for heights and amounts. JSONString quotes safely (a client value never reaches the
// node unescaped — the baseline's GetAddressTxids splices strings, plan F-5; this does not).
func JSONString(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return json.RawMessage(b)
}

// JSONNumber encodes an integer parameter.
func JSONNumber(n int64) json.RawMessage {
	return json.RawMessage(strconv.FormatInt(n, 10))
}
