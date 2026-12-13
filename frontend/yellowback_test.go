// Copyright (c) 2026 The Ycash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

// Offline tests for the Yellowback service: a fake node answering every yed_* RPC from the
// node's contract (testdata/yellowback/contract.json, kept equal to
// ycash-dd/doc/yellowback-rpc-contract.json by the workspace's `make spec`), the same trick as
// YecWallet's offline QTest. Plan section 6.2.
package frontend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"math"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/walletrpc"
)

// contract is the node's RPC contract: method -> {"args": ..., "returns": ...}.
type contract map[string]json.RawMessage

func loadContract(t *testing.T) contract {
	t.Helper()
	data, err := ioutil.ReadFile("../testdata/yellowback/contract.json")
	if err != nil {
		t.Fatalf("contract fixture: %v", err)
	}
	var c contract
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatalf("contract fixture: %v", err)
	}
	return c
}

func (c contract) returns(t *testing.T, method string) json.RawMessage {
	t.Helper()
	var entry struct {
		Returns json.RawMessage `json:"returns"`
	}
	raw, ok := c[method]
	if !ok {
		t.Fatalf("%s is not in the contract", method)
	}
	if err := json.Unmarshal(raw, &entry); err != nil || len(entry.Returns) == 0 {
		t.Fatalf("%s: no returns in the contract", method)
	}
	return entry.Returns
}

// fakeNode answers RawRequest from the contract's example values, records the calls, and can
// be told to fail a method with a node-style error. It is installed as common.RawRequest, the
// tree's own stub pattern (common_test.go, frontend_test.go).
type fakeNode struct {
	t        *testing.T
	contract contract
	calls    []string
	params   map[string][]json.RawMessage
	fail     map[string]error
}

func newFakeNode(t *testing.T) *fakeNode {
	return &fakeNode{t: t, contract: loadContract(t), params: map[string][]json.RawMessage{}, fail: map[string]error{}}
}

// vaultFixture is a set_* / vault_* answer captured from a ycash-dd node
// (testdata/vault/<method>.json; on upgrade/quantum-vaults a regtest node at rpcversion 7). The
// answers are the fixtures; the node's machine-readable contract (vault-rpc-contract.json, copied
// beside them with vault-rpc.md) backs the reverse check in yellowback_contract_test.go.
func vaultFixture(t *testing.T, method string) json.RawMessage {
	t.Helper()
	data, err := ioutil.ReadFile("../testdata/vault/" + method + ".json")
	if err != nil {
		t.Fatalf("vault fixture: %v", err)
	}
	return json.RawMessage(data)
}

func (f *fakeNode) RawRequest(method string, params []json.RawMessage) (json.RawMessage, error) {
	f.calls = append(f.calls, method)
	f.params[method] = params
	if err, ok := f.fail[method]; ok {
		return nil, err
	}
	if common.VaultMethods[method] {
		return vaultFixture(f.t, method), nil
	}
	if method == "getblockchaininfo" {
		return json.RawMessage(fakeBlockchainInfo), nil
	}
	return f.contract.returns(f.t, method), nil
}

// fakeBlockchainInfo is the stock RPC's answer on a regtest ycash-dd upgrade/vault node at height
// 232 (every earlier upgrade active from height 1, the vault upgrade scheduled at 233 with
// -nuparams=6d5b7a31:233, which implies PQREADY at the same height on a rpcversion 14 node), with the
// one case GetChainInfo exists for: the next block's branch id differs from the tip's (the block
// before a network upgrade). PQREADY and Vault at one height is the fast testnet's schedule: the
// epoch from that block is Vault's, so nextblock is 6d5b7a31 and 50515231 is in force at no height.
const fakeBlockchainInfo = `{"chain":"regtest","blocks":232,"bestblockhash":"0a27ab27467ff304d7d602ea5227a0d5410425a9809bdbb9331f8b4df0e15278",
 "upgrades":{"5ba81b19":{"name":"Overwinter","activationheight":1,"status":"active","info":"x"},
  "76b809bb":{"name":"Sapling","activationheight":1,"status":"active","info":"x"},
  "374d694f":{"name":"Ycash","activationheight":1,"status":"active","info":"x"},
  "8e471bd6":{"name":"Blossom","activationheight":1,"status":"active","info":"x"},
  "66314da3":{"name":"Heartwood","activationheight":1,"status":"active","info":"x"},
  "19bd2d2f":{"name":"Canopy","activationheight":1,"status":"active","info":"x"},
  "50515231":{"name":"PQReady","activationheight":233,"status":"pending","info":"Ycash post-quantum transparent signatures and addresses"},
  "6d5b7a31":{"name":"Vault","activationheight":233,"status":"pending","info":"Ycash vault primitive (docs/plans/yellowback-upgrade-plan.md)"}},
 "consensus":{"chaintip":"19bd2d2f","nextblock":"6d5b7a31"}}`

// install makes node the process's RawRequest for the test and restores the previous one after.
func install(t *testing.T, node *fakeNode) {
	t.Helper()
	previous := common.RawRequest
	common.RawRequest = node.RawRequest
	t.Cleanup(func() { common.RawRequest = previous })
}

func newService(t *testing.T) (*YellowbackStreamer, *fakeNode) {
	node := newFakeNode(t)
	install(t, node)
	capability := common.YellowbackCapability{Enabled: true, RPCVersion: common.KnownRPCVersion, Network: "regtest"}
	logger := logrus.New()
	logger.SetOutput(ioutil.Discard)
	return NewYellowbackStreamer(capability, logger.WithField("test", t.Name())), node
}

// fakeStream collects what a streaming handler sends.
type fakeStream struct {
	grpc.ServerStream
	rows []interface{}
}

func (s *fakeStream) Send(m interface{}) error { s.rows = append(s.rows, m); return nil }
func (s *fakeStream) Context() context.Context { return context.Background() }

type vaultStream struct{ fakeStream }

func (s *vaultStream) Send(m *walletrpc.YedVault) error { return s.fakeStream.Send(m) }

type claimableStream struct{ fakeStream }

func (s *claimableStream) Send(m *walletrpc.YedClaimable) error { return s.fakeStream.Send(m) }

type attestationStream struct{ fakeStream }

func (s *attestationStream) Send(m *walletrpc.YedAttestation) error { return s.fakeStream.Send(m) }

type attestorStream struct{ fakeStream }

func (s *attestorStream) Send(m *walletrpc.YedAttestor) error { return s.fakeStream.Send(m) }

type tokenStream struct{ fakeStream }

func (s *tokenStream) Send(m *walletrpc.YedToken) error { return s.fakeStream.Send(m) }

// assertMatchesContract re-encodes the message with encoding/json (its json tags are the
// contract's names) and checks every field the message carries against the contract example.
// A message may carry a subset of the result's fields, never a differently named or typed one.
func assertMatchesContract(t *testing.T, method string, got interface{}, example json.RawMessage) {
	t.Helper()
	var want map[string]interface{}
	if err := json.Unmarshal(example, &want); err != nil {
		t.Fatalf("%s: contract example is not an object", method)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	var have map[string]interface{}
	if err := json.Unmarshal(encoded, &have); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	compareObjects(t, method, have, want)
}

func compareObjects(t *testing.T, path string, have, want map[string]interface{}) {
	t.Helper()
	for key, hv := range have {
		if key == "serverVersion" { // added by this server, not in the node's result
			continue
		}
		wv, ok := want[key]
		if !ok {
			t.Errorf("%s.%s: the message carries a field the contract does not name", path, key)
			continue
		}
		compareValues(t, path+"."+key, hv, wv)
	}
	// omitempty drops zero values; every contract field with a non-zero example that the
	// message declares must therefore be present. Fields the message does not declare are
	// allowed (a subset), so a missing key is only an error when it is a declared field with a
	// non-zero example — detected through the struct's json tags by the caller's type.
}

func compareValues(t *testing.T, path string, have, want interface{}) {
	t.Helper()
	switch hv := have.(type) {
	case map[string]interface{}:
		wv, ok := want.(map[string]interface{})
		if !ok {
			t.Errorf("%s: message has an object, contract has %T", path, want)
			return
		}
		compareObjects(t, path, hv, wv)
	case []interface{}:
		wv, ok := want.([]interface{})
		if !ok {
			t.Errorf("%s: message has an array, contract has %T", path, want)
			return
		}
		if len(hv) != len(wv) {
			t.Errorf("%s: %d elements, contract has %d", path, len(hv), len(wv))
			return
		}
		for i := range hv {
			compareValues(t, path+"[]", hv[i], wv[i])
		}
	default:
		if !reflect.DeepEqual(have, want) {
			t.Errorf("%s: message has %v (%T), contract has %v (%T)", path, have, have, want, want)
		}
	}
}

// declaredFields lists the json names a generated message declares (its non-XXX fields).
func declaredFields(msg interface{}) map[string]bool {
	out := map[string]bool{}
	typ := reflect.TypeOf(msg).Elem()
	for i := 0; i < typ.NumField(); i++ {
		tag := typ.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		out[strings.Split(tag, ",")[0]] = true
	}
	return out
}

// assertNonZeroFieldsPresent: every declared field whose contract example is non-zero must
// survive the round trip (guards against a type mismatch that silently zeroes a field).
func assertNonZeroFieldsPresent(t *testing.T, method string, msg interface{}, example json.RawMessage) {
	t.Helper()
	var want map[string]interface{}
	if err := json.Unmarshal(example, &want); err != nil {
		return
	}
	encoded, _ := json.Marshal(msg)
	var have map[string]interface{}
	_ = json.Unmarshal(encoded, &have)
	for name := range declaredFields(msg) {
		wv, ok := want[name]
		if !ok || wv == nil {
			continue
		}
		if isZero(wv) {
			continue
		}
		if _, present := have[name]; !present {
			t.Errorf("%s.%s: contract example is %v but the field decoded as zero", method, name, wv)
		}
	}
}

func isZero(v interface{}) bool {
	switch x := v.(type) {
	case float64:
		return x == 0
	case string:
		return x == ""
	case bool:
		return !x
	case []interface{}:
		return len(x) == 0
	case map[string]interface{}:
		return len(x) == 0
	}
	return v == nil
}

const exampleTxid = "6a1f2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8"

// TestUnaryMethodsMatchContract calls every unary method with a valid input and checks the
// answer field by field against the contract's example.
func TestUnaryMethodsMatchContract(t *testing.T) {
	svc, node := newService(t)
	ctx := context.Background()
	cases := []struct {
		method string
		call   func() (interface{}, error)
	}{
		{"yed_getinfo", func() (interface{}, error) { return svc.GetYellowbackInfo(ctx, &walletrpc.Empty{}) }},
		{"yed_getprice", func() (interface{}, error) { return svc.GetPrice(ctx, &walletrpc.HeightFilter{Height: 331}) }},
		{"yed_getstats", func() (interface{}, error) { return svc.GetStats(ctx, &walletrpc.Empty{}) }},
		{"yed_getactivation", func() (interface{}, error) { return svc.GetActivation(ctx, &walletrpc.Empty{}) }},
		{"yed_gettxinfo", func() (interface{}, error) { return svc.GetTxInfo(ctx, &walletrpc.YedTxid{Txid: exampleTxid}) }},
		{"yed_validaterawtransaction", func() (interface{}, error) {
			return svc.ValidateRawTransaction(ctx, &walletrpc.RawTransaction{Data: []byte{4, 0, 0, 0x80}})
		}},
		{"yed_decodepayload", func() (interface{}, error) { return svc.DecodePayload(ctx, &walletrpc.YedHex{Hex: "59420301"}) }},
		{"yed_getvault", func() (interface{}, error) { return svc.GetVault(ctx, &walletrpc.YedTxid{Txid: exampleTxid}) }},
		{"yed_getnotice", func() (interface{}, error) { return svc.GetNotice(ctx, &walletrpc.YedTxid{Txid: exampleTxid}) }},
		{"yed_estimatecollateral", func() (interface{}, error) {
			return svc.EstimateCollateral(ctx, &walletrpc.YedMintQuery{Cents: 100000, LockBlocks: 48})
		}},
		{"yed_estimatefee", func() (interface{}, error) {
			return svc.EstimateFee(ctx, &walletrpc.YedFeeQuery{MintedCents: 100000})
		}},
		{"yed_getfeepayee", func() (interface{}, error) {
			return svc.GetFeePayee(ctx, &walletrpc.YedPayeeQuery{RefHeight: 329})
		}},
		{"yed_buildbundle", func() (interface{}, error) {
			return svc.BuildBundle(ctx, &walletrpc.YedBundleQuery{RefHeight: 329, SelectorHex: ""})
		}},
		{"yed_getselection", func() (interface{}, error) {
			return svc.GetSelection(ctx, &walletrpc.YedBundleQuery{RefHeight: 329, SelectorHex: "ab"})
		}},
	}
	for _, c := range cases {
		t.Run(c.method, func(t *testing.T) {
			got, err := c.call()
			if err != nil {
				t.Fatalf("%v", err)
			}
			example := node.contract.returns(t, c.method)
			assertMatchesContract(t, c.method, got, example)
			assertNonZeroFieldsPresent(t, c.method, got, example)
			if last := node.calls[len(node.calls)-1]; last != c.method {
				t.Errorf("called %s, want %s", last, c.method)
			}
		})
	}
	if info, err := svc.GetYellowbackInfo(ctx, &walletrpc.Empty{}); err != nil || info.ServerVersion != common.ServerVersion {
		t.Errorf("serverVersion = %q, want %q", info.GetServerVersion(), common.ServerVersion)
	}
}

// TestUnaryInfoMintRequiresArmed: rpcversion 4's yed_getinfo.mintRequiresArmed (hardening H-1)
// reaches the client. The contract example is false, which the field-by-field check above cannot
// tell from a dropped field, so the fake node answers true here.
func TestUnaryInfoMintRequiresArmed(t *testing.T) {
	svc, node := newService(t)
	var info map[string]interface{}
	if err := json.Unmarshal(node.contract.returns(t, "yed_getinfo"), &info); err != nil {
		t.Fatal(err)
	}
	if _, ok := info["mintRequiresArmed"]; !ok {
		t.Fatal("contract yed_getinfo has no mintRequiresArmed (rpcversion 4)")
	}
	info["mintRequiresArmed"] = true
	encoded, _ := json.Marshal(map[string]interface{}{"returns": info})
	node.contract["yed_getinfo"] = encoded
	got, err := svc.GetYellowbackInfo(context.Background(), &walletrpc.Empty{})
	if err != nil || !got.MintRequiresArmed {
		t.Fatalf("mintRequiresArmed not passed through: %+v err=%v", got, err)
	}
}

// TestStreamingMethodsMatchContract does the same for the four streams.
func TestStreamingMethodsMatchContract(t *testing.T) {
	svc, node := newService(t)
	check := func(method string, rows []interface{}) {
		t.Helper()
		var examples []json.RawMessage
		if err := json.Unmarshal(node.contract.returns(t, method), &examples); err != nil {
			t.Fatalf("%s: contract example is not an array", method)
		}
		if len(rows) != len(examples) {
			t.Fatalf("%s: streamed %d rows, contract has %d", method, len(rows), len(examples))
		}
		for i := range rows {
			assertMatchesContract(t, method, rows[i], examples[i])
			assertNonZeroFieldsPresent(t, method, rows[i], examples[i])
		}
	}
	vs := &vaultStream{}
	if err := svc.ListVaults(&walletrpc.YedVaultFilter{Status: "ACTIVE", Count: 10}, vs); err != nil {
		t.Fatal(err)
	}
	check("yed_listvaults", vs.rows)
	if p := node.params["yed_listvaults"]; len(p) != 2 || string(p[0]) != `"ACTIVE"` || string(p[1]) != "10" {
		t.Errorf("yed_listvaults params = %s", p)
	}
	cs := &claimableStream{}
	if err := svc.ListClaimable(&walletrpc.Empty{}, cs); err != nil {
		t.Fatal(err)
	}
	check("yed_listclaimable", cs.rows)
	as := &attestationStream{}
	if err := svc.GetAttestations(&walletrpc.Empty{}, as); err != nil {
		t.Fatal(err)
	}
	check("yed_getattestations", as.rows)
	ls := &attestorStream{}
	if err := svc.ListAttestors(&walletrpc.HeightFilter{}, ls); err != nil {
		t.Fatal(err)
	}
	check("yed_listattestors", ls.rows)
	if p := node.params["yed_listattestors"]; len(p) != 0 {
		t.Errorf("yed_listattestors with height 0 must send no params, sent %s", p)
	}
	ts := &tokenStream{}
	if err := svc.GetAddressTokens(&walletrpc.YedAddressList{Addresses: []string{"yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij", "smFv3B1FhYXS2ZU1e54x9sdLfq7e46YhxVT"}, MinHeight: 300}, ts); err != nil {
		t.Fatal(err)
	}
	check("yed_listtokens", ts.rows)
	if p := node.params["yed_listtokens"]; len(p) != 2 || string(p[0]) != `["yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij","smFv3B1FhYXS2ZU1e54x9sdLfq7e46YhxVT"]` || string(p[1]) != "300" {
		t.Errorf("yed_listtokens params = %s", p)
	}
}

// TestParamsEncoding: strings are JSON-quoted (never spliced), numbers are numbers, optionals
// are omitted when zero.
func TestParamsEncoding(t *testing.T) {
	svc, node := newService(t)
	ctx := context.Background()
	_, _ = svc.GetTxInfo(ctx, &walletrpc.YedTxid{Txid: exampleTxid})
	if p := node.params["yed_gettxinfo"]; len(p) != 1 || string(p[0]) != `"`+exampleTxid+`"` {
		t.Errorf("yed_gettxinfo params = %s", p)
	}
	_, _ = svc.GetPrice(ctx, &walletrpc.HeightFilter{})
	if p := node.params["yed_getprice"]; len(p) != 0 {
		t.Errorf("yed_getprice at the tip must send no params, sent %s", p)
	}
	_, _ = svc.EstimateCollateral(ctx, &walletrpc.YedMintQuery{Cents: 5, LockBlocks: 6, PriceMicroUsd: 7})
	if p := node.params["yed_estimatecollateral"]; len(p) != 3 || string(p[0]) != "5" || string(p[2]) != "7" {
		t.Errorf("yed_estimatecollateral params = %s", p)
	}
	_, _ = svc.ValidateRawTransaction(ctx, &walletrpc.RawTransaction{Data: []byte{0xde, 0xad}})
	if p := node.params["yed_validaterawtransaction"]; len(p) != 1 || string(p[0]) != `"dead"` {
		t.Errorf("yed_validaterawtransaction params = %s", p)
	}
}

// TestNodeErrorsAreFailedPrecondition: the node's error identifier reaches the client verbatim.
func TestNodeErrorsAreFailedPrecondition(t *testing.T) {
	svc, node := newService(t)
	node.fail["yed_buildbundle"] = errors.New("-8: bundle-insufficient: 2 of 3 selected attestors fresh") // btcjson.RPCError.Error()'s form
	_, err := svc.BuildBundle(context.Background(), &walletrpc.YedBundleQuery{RefHeight: 329})
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.FailedPrecondition || !strings.HasPrefix(st.Message(), "bundle-insufficient") {
		t.Fatalf("got %v, want FAILED_PRECONDITION bundle-insufficient…", err)
	}
	node.fail["yed_getvault"] = errors.New("-5: vault-not-found")
	_, err = svc.GetVault(context.Background(), &walletrpc.YedTxid{Txid: exampleTxid})
	if st, _ := status.FromError(err); st.Code() != codes.FailedPrecondition || st.Message() != "vault-not-found" {
		t.Fatalf("got %v, want FAILED_PRECONDITION vault-not-found", err)
	}
	// A transport failure is UNAVAILABLE.
	node.fail["yed_getstats"] = errors.New("connection refused")
	_, err = svc.GetStats(context.Background(), &walletrpc.Empty{})
	if st, _ := status.FromError(err); st.Code() != codes.Unavailable {
		t.Fatalf("got %v, want UNAVAILABLE", err)
	}
}

// TestInputValidation: malformed input never reaches the node.
func TestInputValidation(t *testing.T) {
	svc, node := newService(t)
	ctx := context.Background()
	bad := []func() error{
		func() error { _, err := svc.GetTxInfo(ctx, &walletrpc.YedTxid{Txid: "not-hex"}); return err },
		func() error { _, err := svc.GetVault(ctx, nil); return err },
		func() error { _, err := svc.DecodePayload(ctx, &walletrpc.YedHex{Hex: "abc"}); return err },
		func() error {
			_, err := svc.EstimateCollateral(ctx, &walletrpc.YedMintQuery{Cents: 0, LockBlocks: 1})
			return err
		},
		func() error { _, err := svc.EstimateFee(ctx, &walletrpc.YedFeeQuery{MintedCents: 0}); return err },
		// uint64 amounts past int64 would wrap negative on the way to the node.
		func() error {
			_, err := svc.EstimateCollateral(ctx, &walletrpc.YedMintQuery{Cents: 1 << 63, LockBlocks: 1})
			return err
		},
		func() error {
			_, err := svc.EstimateCollateral(ctx, &walletrpc.YedMintQuery{Cents: 1, LockBlocks: 1, PriceMicroUsd: 1 << 63})
			return err
		},
		func() error { _, err := svc.EstimateFee(ctx, &walletrpc.YedFeeQuery{MintedCents: 1 << 63}); return err },
		func() error {
			_, err := svc.EstimateFee(ctx, &walletrpc.YedFeeQuery{MintedCents: 1, PriceMicroUsd: math.MaxUint64})
			return err
		},
		func() error {
			_, err := svc.BuildBundle(ctx, &walletrpc.YedBundleQuery{RefHeight: 1, SelectorHex: strings.Repeat("ab", 37)})
			return err
		},
		func() error { _, err := svc.ValidateRawTransaction(ctx, &walletrpc.RawTransaction{}); return err },
		func() error {
			return svc.ListVaults(&walletrpc.YedVaultFilter{Count: maxListCount + 1}, &vaultStream{})
		},
		func() error { return svc.GetAddressTokens(&walletrpc.YedAddressList{}, &tokenStream{}) },
		func() error {
			return svc.GetAddressTokens(&walletrpc.YedAddressList{Addresses: []string{""}}, &tokenStream{})
		},
		func() error {
			return svc.GetAddressTokens(&walletrpc.YedAddressList{Addresses: make([]string, maxAddresses+1)}, &tokenStream{})
		},
	}
	for i, f := range bad {
		if st, _ := status.FromError(f()); st.Code() != codes.InvalidArgument {
			t.Errorf("case %d: want INVALID_ARGUMENT, got %v", i, st)
		}
	}
	if len(node.calls) != 0 {
		t.Errorf("the node was called for malformed input: %v", node.calls)
	}
}

// TestInputValidationRawTxSize (audit 06/L-2, V6-N1): ValidateRawTransaction admits a raw
// transaction up to the node's post-Sapling limit (2 000 000 bytes) and refuses a larger one
// without calling the node. 394 000 bytes is YEW's largest YED transfer (250 Falcon-held inputs),
// which the old 200 kB cap refused.
func TestInputValidationRawTxSize(t *testing.T) {
	ctx := context.Background()
	for _, n := range []int{394000, maxRawTxBytes - 1, maxRawTxBytes} {
		svc, node := newService(t)
		svc.limiter = nil // the size gate is under test here, not the limiter
		if _, err := svc.ValidateRawTransaction(ctx, &walletrpc.RawTransaction{Data: make([]byte, n)}); err != nil {
			t.Fatalf("%d bytes: %v", n, err)
		}
		p := node.params["yed_validaterawtransaction"]
		if len(p) != 1 || len(p[0]) != 2*n+2 { // the hex string, quoted
			t.Fatalf("%d bytes: the node received %d bytes of params, want %d", n, len(p[0]), 2*n+2)
		}
	}
	svc, node := newService(t)
	svc.limiter = nil
	_, err := svc.ValidateRawTransaction(ctx, &walletrpc.RawTransaction{Data: make([]byte, maxRawTxBytes+1)})
	if st, _ := status.FromError(err); st.Code() != codes.InvalidArgument {
		t.Fatalf("%d bytes: want INVALID_ARGUMENT, got %v", maxRawTxBytes+1, err)
	}
	if len(node.calls) != 0 {
		t.Fatalf("an oversized transaction reached the node: %v", node.calls)
	}
}

// TestAllowListCoversContract: every yed_* method of the contract is either proxied or listed
// as not offered with a reason, and every proxied method exists in the contract.
func TestAllowListCoversContract(t *testing.T) {
	c := loadContract(t)
	for method := range c {
		if !strings.HasPrefix(method, "yed_") {
			continue
		}
		_, offered := common.YedMethods[method]
		_, declined := common.NotOffered[method]
		if offered == declined {
			t.Errorf("%s: must be in exactly one of YedMethods and NotOffered (offered=%v, declined=%v)", method, offered, declined)
		}
	}
	for method := range common.YedMethods {
		if _, ok := c[method]; !ok {
			t.Errorf("%s is allow-listed but not in the contract", method)
		}
	}
	for method := range common.NotOffered {
		if _, ok := c[method]; !ok {
			t.Errorf("%s is in NotOffered but not in the contract", method)
		}
	}
}

// TestAllowListIsTheOnlyPath: a method outside the list is refused before any node call.
func TestAllowListIsTheOnlyPath(t *testing.T) {
	node := newFakeNode(t)
	install(t, node)
	_, err := common.CallYed(context.Background(), "yed_mint")
	if st, _ := status.FromError(err); st.Code() != codes.Internal || len(node.calls) != 0 {
		t.Fatalf("yed_mint must be refused without a node call: %v %v", err, node.calls)
	}
}

// TestProbe: a node without the yed_* commands, wrong rpcversion, and the good case. From
// rpcversion 5 there is no "yellowback" experimental feature (upgrade plan finding (31)): the
// node registers the yed_* commands only where the vault upgrade and a YED attestor set are
// configured, so "Method not found" is the stock answer and the probe never asks for features.
func TestProbe(t *testing.T) {
	node := newFakeNode(t)
	install(t, node)
	node.fail["yed_getinfo"] = errors.New("-32601: Method not found")
	capability, err := common.ProbeYellowback()
	if err != nil || capability.Enabled {
		t.Fatalf("stock node: got enabled=%v err=%v", capability.Enabled, err)
	}
	for _, m := range node.calls {
		if m == "getexperimentalfeatures" {
			t.Fatal("the probe must not depend on getexperimentalfeatures (rpcversion 5)")
		}
	}
	node = newFakeNode(t)
	install(t, node)
	capability, err = common.ProbeYellowback()
	if err != nil || !capability.Enabled || !common.RPCVersionAccepted(capability.RPCVersion) || capability.Network != "regtest" {
		t.Fatalf("yellowback node: got %+v err=%v", capability, err)
	}
	// beta3 (R-1, B3-D5): a beta2 node (9) and a beta3 node (10) are both served.
	for _, v := range []int{common.MinRPCVersion, common.KnownRPCVersion} {
		node = newFakeNode(t)
		install(t, node)
		node.contract["yed_getinfo"] = json.RawMessage(fmt.Sprintf(`{"returns": {"rpcversion": %d, "network": "regtest"}}`, v))
		if capability, err := common.ProbeYellowback(); err != nil || !capability.Enabled || capability.RPCVersion != int64(v) {
			t.Fatalf("rpcversion %d must be served: %+v err=%v", v, capability, err)
		}
	}
	// rpcversion 8 (pre-D-9 post-quantum addresses) and a future 11 are both refused.
	for _, v := range []int{common.MinRPCVersion - 1, common.KnownRPCVersion + 1} {
		node = newFakeNode(t)
		install(t, node)
		node.contract["yed_getinfo"] = json.RawMessage(fmt.Sprintf(`{"returns": {"rpcversion": %d, "network": "regtest"}}`, v))
		if _, err := common.ProbeYellowback(); err == nil {
			t.Fatalf("rpcversion %d must be refused", v)
		}
	}
	node = newFakeNode(t)
	install(t, node)
	node.fail["yed_getinfo"] = errors.New("connection refused")
	if _, err := common.ProbeYellowback(); err == nil {
		t.Fatal("a transport failure must be an error")
	}
	node = newFakeNode(t)
	install(t, node)
	node.fail["yed_getinfo"] = errors.New("-28: Loading block index...")
	if _, err := common.ProbeYellowback(); err == nil {
		t.Fatal("a node RPC error other than Method not found must be an error")
	}
}

// TestYedToTransparent: known-answer vectors. The regtest pair is from a ycash-dd regtest node
// (yed_getnewaddress / yed_validateaddress, 2026-09-23); the mainnet and testnet pairs from an
// independent base58check implementation over the key hash 1f2e…d3c4 with the version bytes of
// ycash-dd/src/yellowback/params.cpp and ref/ycash/src/chainparams.cpp. Mainnet is yb… (0x1FDD,
// owner decision D-Q-21); the retired ye… (0x1FE4) no longer maps.
func TestYedToTransparent(t *testing.T) {
	vectors := map[string]string{
		"yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij": "smFv3B1FhYXS2ZU1e54x9sdLfq7e46YhxVT", // regtest, from the node
		"ybFo2yU7UCQFTYxbTrzPktM8JcR2GmuypZg": "s1Q3cZRF4QCVySdHFdrJJhMpiKhX62RnGoD", // mainnet (yb, D-Q-21)
		"yt9zNL2da1yiFuAT6tcP9FcZM3bqtc53TR7": "smFtMtFjTns1UasUhJac3Z2VTvgbubcg77f", // testnet
		"yr9JMQV98U5PsozkfmWiYpzCQu5ZB2quPEn": "smFtMtFjTns1UasUhJac3Z2VTvgbubcg77f", // regtest, same hash
	}
	for yed, want := range vectors {
		got, ok := yedToTransparent(yed)
		if !ok || got != want {
			t.Errorf("%s -> %q (%v), want %s", yed, got, ok, want)
		}
	}
	for _, notYed := range []string{
		"smFv3B1FhYXS2ZU1e54x9sdLfq7e46YhxVT",                                    // already transparent: unchanged, false
		"yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ii",                                    // bad checksum
		"ye5AFsECVAfVbGza52vizHE2p1wpsg7hdWq",                                    // the retired mainnet ye… version
		"yrs2Uk7esRMiR7LjofAMYfgnNABpTKjkRKSp8Demg3quRHHEaEvqi",                  // post-quantum (no transparent twin)
		"ys1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq", // shielded
		"", "yr",
	} {
		if got, ok := yedToTransparent(notYed); ok {
			t.Errorf("%q must not convert, got %q", notYed, got)
		}
	}
}

// TestTaddrOfMapsYedAddresses: with the switch on, taddrOf hands the taddr RPCs the transparent
// form of a YED address and leaves transparent input alone; off, it changes nothing — so the
// baseline's checkTaddress sees exactly what it always saw.
func TestTaddrOfMapsYedAddresses(t *testing.T) {
	YellowbackAddresses = false
	if got, err := taddrOf("yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij"); err != nil || got != "yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij" {
		t.Fatalf("switch off must not map: %q %v", got, err)
	}
	YellowbackAddresses = true
	defer func() { YellowbackAddresses = false }()
	if got, err := taddrOf("yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij"); err != nil || got != "smFv3B1FhYXS2ZU1e54x9sdLfq7e46YhxVT" {
		t.Fatalf("mapping: %q %v", got, err)
	}
	if got, err := taddrOf("smFv3B1FhYXS2ZU1e54x9sdLfq7e46YhxVT"); err != nil || got != "smFv3B1FhYXS2ZU1e54x9sdLfq7e46YhxVT" {
		t.Fatalf("transparent input must pass unchanged: %q %v", got, err)
	}
	mapped, _ := taddrOf("yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij")
	if err := checkTaddress(mapped); err != nil {
		t.Fatalf("the mapped address must satisfy the baseline regex: %v", err)
	}
}

// pqAddressVectors: post-quantum YED addresses (quantum spec section 4.1, D-9): Base58Check of the
// 3-byte version of (network, YED, scheme) || key hash a1b2…8f90, from an independent base58check
// implementation (the workspace venv's Python) with the versions of the node's D-9 change (main
// ybs 0x56B044 / ybf 0x56AEDE, test yts 0x572330 / ytf 0x5721C9, regtest yrs 0x5715AA / yrf
// 0x571444); the same scheme and key hash as the pre-D-9 vectors these replace (the last, the node's
// vault_getnewowner owner of testdata/vault, re-encoded). The shared vectors file is checked in
// TestPQAddressSharedVectors.
var pqAddressVectors = []string{
	"ybs3X4pcEUunYbKiws3N3LpX22ttkmAY3ZZhjitVx27wrHWd3QAx9", // mainnet, scheme 1
	"ybf3cZfbZ3qURX42uNVqqdMiNo44HgSSN5rtPBYsh6FMTSr3Zp8gg", // mainnet, scheme 2
	"yts49vrQhyYdq88qfMdAKukz3AYiTQHdnmdZJvFM5ZGWZui7tAiPH", // testnet, scheme 1
	"ytf2JgXAaWcu2pjL3AB4WCLro9nmNbuqGR96tGfa8jQGAgYtCrK2h", // testnet, scheme 2
	"yrs2Uk7esRMiR7LjofAMYfgnNABpTKjkRKSp8Demg3quRHHEaEvqi", // regtest, scheme 1
	"yrf2aExeBzHQJ353mAcqLxDyivLyzF1ejqjzmgK9R7yK2Scau49Nj", // regtest, scheme 2
	"yrs38jq2hd7J9j57a7VdJB3ySfcw1dTtbTvBAVphphG5wjCFCXDhb", // regtest, from the node: vault_getnewowner, key hash f7f8…89e2 (testdata/vault)
}

// pqPlainVectors: post-quantum YED address -> the plain-YEC address (sqf…/sqs…, tqf…/tqs…,
// rqf…/rqs…; D-Q-20, D-9) of the same TX_PQPKH script. The scheme and key hash of each pair are the
// pre-D-9 vectors' (the mainnet pairs the node's src/test/pq_standard_tests.cpp, keyHash 32×0x5a; the
// regtest pairs a regtest node's vault_getnewowner / validateaddress answers, the pairs ycash-infra's
// yindex tests carried), re-encoded under the D-9 versions by an independent implementation (the
// workspace venv's Python base58check).
var pqPlainVectors = [][2]string{
	{"ybs2yeQAU6HatHuTWtMW3GUy4Aa3MXFt8eXxkjSEHZqHM2zHYK76X", "sqs34vhLJ1Z48caj6wiH9djY5eGjoq4NiLuf9M1cew8STzJkZtyAr"},
	{"ybf359F9nfDGmDdmUPoyqZ2AQvjCtSXnTAq9QC6c2dxgxCKgiEFio", "sqf3ARYKcaUk1YK34TAkwvGjSQRuLkLH2sCqnofzQ1Fr59eA2Past"},
	{"yts3cWRxwavSApiaENwJKqRS5JDs4ANysrbpKvo5R6yr4fBm15dEx", "tqs34gfTMJi8EMG9RYTBFgzMbTptT9kTNYcGixCaDEadcWRpg4MCp"},
	{"yrs2wCox3ZNcy8vFFh8wejMoNVDfSRKfdjwrp3q4fipDxaJRZPzW3", "rqs453qxBF36FCu5fMdq9iVHY25HYqrsBUjqEZTDkkwEN1jMu8gmf"}, // SLH-DSA
	{"yrf1yW8ubn3p8Wf9XWuksXcZs562YHJTTjqdnLuWym3qJQ8SeGH2b", "rqf37MAujTiHQadywBQeNWk42bweehqf1UdcCrXg4oAqhqZQhCebM"}, // Falcon
	{"yrs38jq2hd7J9j57a7VdJB3ySfcw1dTtbTvBAVphphG5wjCFCXDhb", "rqs4Gas2qJmmRo3wymzWoABTcCUZ84169Ci9b1SrujP6MAdByXeHE"}, // testdata/vault's owner
}

// TestTaddrOfMapsPQAddresses: a post-quantum YED address maps to the plain sq…/tq…/rq… form of the
// same TX_PQPKH script (the form the node's address index renders), a plain PQ address passes
// unchanged, and both satisfy checkTaddress; malformed near-misses (bad checksum, unregistered
// scheme, the retired ye… PQ version, a P2PKH-length or garbage string) do not.
func TestTaddrOfMapsPQAddresses(t *testing.T) {
	YellowbackAddresses = true
	defer func() { YellowbackAddresses = false }()
	for _, a := range pqAddressVectors {
		if len(a) != yedPQAddressLen || !isYedPQAddress(a) {
			t.Errorf("%s: not recognised as a PQ YED address", a)
		}
	}
	for _, v := range pqPlainVectors {
		if got, err := taddrOf(v[0]); err != nil || got != v[1] {
			t.Errorf("taddrOf(%s) = %q %v, want %s", v[0], got, err, v[1])
		}
		if got, err := taddrOf(v[1]); err != nil || got != v[1] {
			t.Errorf("taddrOf(%s) = %q %v: a plain PQ address passes unchanged", v[1], got, err)
		}
		if !isPlainPQAddress(v[1]) || isPlainPQAddress(v[0]) || isYedPQAddress(v[1]) {
			t.Errorf("%s / %s: plain and YED PQ forms confused", v[0], v[1])
		}
		if err := checkTaddress(v[1]); err != nil {
			t.Errorf("checkTaddress(%s): %v", v[1], err)
		}
		if err := checkTaddress(v[0]); err == nil {
			t.Errorf("checkTaddress(%s): an unmapped YED PQ address must not reach the node", v[0])
		}
	}
	for _, bad := range []string{
		"yr2Tp5VfX9aERxy2khaRBpd7c3FY7nnPNXFgWE9ix6TPjLE4fqeRP", // the pre-D-9 form (2-byte version 0x5710 || scheme 1): refused (clean cut)
		"rq5LdfDfyggmkJz71M7AYoVsjiyhZMAMm7S2diguW13RF2d8n2Rc6", // the pre-D-9 plain form (0x4C51 || scheme 1)
		"sq4ekeYR7pAE7ByLpq428jfiHrrsVyMnSTs58MNJeFMXDFL63vTbT", // the pre-D-9 mainnet plain form (0x4DD9 || scheme 2)
		"yrs2Uk7esRMiR7LjofAMYfgnNABpTKjkRKSp8Demg3quRHHEaEvqj", // bad checksum
		"rqs453qxBF36FCu5fMdq9iVHY25HYqrsBUjqEZTDkkwEN1jMu8gmg", // bad checksum
		"yr2Tp5VfX9aERxy2khaRBpd7c3FY7nnPNXFgWE9ix6TPjLE4fqeRQ", // bad checksum
		"yr2XhZr8RDH5nREfv7PaRpXkob5mME5o4GpxeSe2KtShk7DKFopSv", // scheme 3 (unregistered)
		"ye3VjmRUey82J33xXuSSrLXT9t4GHAtRVLUDwuMfHKhM5XR1uq4Az", // the retired mainnet ye… PQ version 0x56BF
		"rq5LdfDfyggmkJz71M7AYoVsjiyhZMAMm7S2diguW13RF2d8n2Rc7", // bad checksum
		"rq5PXGTPwDkWtSFyHkFsgfPwy5TEQSyCKXUX77YeDfmkDG4jGurKL", // scheme 3 (unregistered)
		"yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij",                   // P2PKH
		"y" + strings.Repeat("z", 52),
		"s" + strings.Repeat("z", 52),
		"",
	} {
		if isYedPQAddress(bad) || isPlainPQAddress(bad) {
			t.Errorf("%s must not be a PQ address", bad)
		}
		if len(bad) == yedPQAddressLen {
			if mapped, _ := taddrOf(bad); checkTaddress(mapped) == nil {
				t.Errorf("%s: a malformed PQ-length address passed checkTaddress as %s", bad, mapped)
			}
		}
	}
	YellowbackAddresses = false
	if got, err := taddrOf(pqPlainVectors[3][0]); err != nil || got != pqPlainVectors[3][0] {
		t.Errorf("switch off: taddrOf must leave a PQ YED address to the baseline, got %q %v", got, err)
	}
	if err := checkTaddress(pqPlainVectors[3][1]); err != nil {
		t.Errorf("switch off: a plain PQ address is chain-wide (D-Q-20) and still valid: %v", err)
	}
}

// pqTaddrNode answers the three address-index RPCs with canned values and records their params.
type pqTaddrNode struct{ params map[string]string }

func (n *pqTaddrNode) RawRequest(method string, params []json.RawMessage) (json.RawMessage, error) {
	n.params[method] = string(params[0])
	switch method {
	case "getaddressbalance":
		return json.RawMessage(`{"balance":150000000,"received":150000000}`), nil
	case "getaddressutxos":
		var req struct{ Addresses []string }
		_ = json.Unmarshal(params[0], &req)
		// The node names a PQ address in its answer as the request named it (getAddressFromIndex).
		return json.RawMessage(fmt.Sprintf(`[{"address":%q,"txid":"%064x","outputIndex":1,"script":"20%064x52c2","satoshis":150000000,"height":205}]`,
			req.Addresses[0], 7, 9)), nil
	case "getaddresstxids":
		return json.RawMessage(`[]`), nil
	case "getrawtransaction":
		// The coinbase lookup (coinbase.go): an ordinary one-input v4 transaction's prefix.
		return json.RawMessage(fmt.Sprintf(`{"hex":"0400008085202f8901%064x00000000","height":205}`, 3)), nil
	}
	return nil, fmt.Errorf("unexpected %s", method)
}

type txidsStream struct{ fakeStream }

func (s *txidsStream) Send(m *walletrpc.RawTransaction) error { return s.fakeStream.Send(m) }

type balanceStream struct {
	fakeStream
	in  []string
	out *walletrpc.Balance
}

func (s *balanceStream) Recv() (*walletrpc.Address, error) {
	if len(s.in) == 0 {
		return nil, io.EOF
	}
	a := s.in[0]
	s.in = s.in[1:]
	return &walletrpc.Address{Address: a}, nil
}
func (s *balanceStream) SendAndClose(b *walletrpc.Balance) error { s.out = b; return nil }

type utxoStream struct{ fakeStream }

func (s *utxoStream) Send(m *walletrpc.GetAddressUtxosReply) error { return s.fakeStream.Send(m) }

// TestPQTaddrMethodsForwardPlainForm: every transparent-address method of CompactTxStreamer
// (GetTaddressTxids, GetTaddressBalance, GetTaddressBalanceStream, GetAddressUtxos,
// GetAddressUtxosStream) takes a plain PQ address and a PQ YED address and asks the node with the
// plain form; P2PKH (and a YED P2PKH address, mapped to s…/sm…) keep working beside them.
func TestPQTaddrMethodsForwardPlainForm(t *testing.T) {
	node := &pqTaddrNode{params: map[string]string{}}
	previous := common.RawRequest
	common.RawRequest = node.RawRequest
	defer func() { common.RawRequest = previous }()
	YellowbackAddresses = true
	defer func() { YellowbackAddresses = false }()
	s := &lwdStreamer{}
	plain, yed := pqPlainVectors[4][1], pqPlainVectors[4][0] // regtest Falcon
	p2pkh := "smFv3B1FhYXS2ZU1e54x9sdLfq7e46YhxVT"
	want := fmt.Sprintf(`{"addresses":[%q,%q,%q]}`, plain, plain, p2pkh)
	for _, in := range [][]string{{plain, yed, "yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij"}} {
		b, err := s.GetTaddressBalance(context.Background(), &walletrpc.AddressList{Addresses: append([]string{}, in...)})
		if err != nil || b.ValueZat != 150000000 || node.params["getaddressbalance"] != want {
			t.Fatalf("GetTaddressBalance: %v %v, node asked %s, want %s", b, err, node.params["getaddressbalance"], want)
		}
		delete(node.params, "getaddressbalance")
		bs := &balanceStream{in: append([]string{}, in...)}
		if err := s.GetTaddressBalanceStream(bs); err != nil || bs.out.ValueZat != 150000000 || node.params["getaddressbalance"] != want {
			t.Fatalf("GetTaddressBalanceStream: %v %v, node asked %s", bs.out, err, node.params["getaddressbalance"])
		}
	}
	for _, a := range []string{plain, yed} {
		r, err := s.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{Addresses: []string{a}})
		if err != nil || len(r.AddressUtxos) != 1 || r.AddressUtxos[0].Address != plain || r.AddressUtxos[0].ValueZat != 150000000 ||
			node.params["getaddressutxos"] != fmt.Sprintf(`{"addresses":[%q]}`, plain) {
			t.Fatalf("GetAddressUtxos(%s): %v %v, node asked %s", a, r, err, node.params["getaddressutxos"])
		}
		us := &utxoStream{}
		if err := s.GetAddressUtxosStream(&walletrpc.GetAddressUtxosArg{Addresses: []string{a}}, us); err != nil || len(us.rows) != 1 {
			t.Fatalf("GetAddressUtxosStream(%s): %v %d rows", a, err, len(us.rows))
		}
		f := &walletrpc.TransparentAddressBlockFilter{Address: a, Range: &walletrpc.BlockRange{
			Start: &walletrpc.BlockID{Height: 1}, End: &walletrpc.BlockID{Height: 300}}}
		if err := s.GetTaddressTxids(f, &txidsStream{}); err != nil || !strings.Contains(node.params["getaddresstxids"], fmt.Sprintf(`[%q]`, plain)) {
			t.Fatalf("GetTaddressTxids(%s): %v, node asked %s", a, err, node.params["getaddresstxids"])
		}
	}
}

func peerCtx(ip net.IP) context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: ip, Port: 5}})
}

// TestRateLimit: a peer past its burst gets RESOURCE_EXHAUSTED before any node call; tokens
// come back with time; peers are independent; the cheap index reads cost a fraction of a token
// (audit E-3: every method is gated).
func TestRateLimit(t *testing.T) {
	svc, node := newService(t)
	now := time.Unix(1700000000, 0)
	svc.limiter = newRateLimiter(3, time.Second)
	svc.limiter.now = func() time.Time { return now }
	ctx := peerCtx(net.IPv4(10, 0, 0, 1))
	for i := 0; i < 3; i++ {
		if _, err := svc.EstimateCollateral(ctx, &walletrpc.YedMintQuery{Cents: 100000, LockBlocks: 48}); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	calls := len(node.calls)
	_, err := svc.BuildBundle(ctx, &walletrpc.YedBundleQuery{RefHeight: 1})
	if st, _ := status.FromError(err); st.Code() != codes.ResourceExhausted || len(node.calls) != calls {
		t.Fatalf("4th call: want RESOURCE_EXHAUSTED without a node call, got %v (%d calls)", err, len(node.calls)-calls)
	}
	other := peerCtx(net.IPv4(10, 0, 0, 2))
	if _, err := svc.EstimateCollateral(other, &walletrpc.YedMintQuery{Cents: 100000, LockBlocks: 48}); err != nil {
		t.Fatalf("another peer must not be limited: %v", err)
	}
	now = now.Add(time.Second)
	if _, err := svc.BuildBundle(ctx, &walletrpc.YedBundleQuery{RefHeight: 1}); err != nil {
		t.Fatalf("one second later one token is back: %v", err)
	}
	// Light calls are limited too, at 1/yedCostLight per token.
	svc.limiter = newRateLimiter(1, time.Hour)
	svc.limiter.now = func() time.Time { return now }
	for i := 0; i < int(1/yedCostLight); i++ {
		if _, err := svc.GetVault(ctx, &walletrpc.YedTxid{Txid: exampleTxid}); err != nil {
			t.Fatalf("light call %d: %v", i, err)
		}
	}
	_, err = svc.GetVault(ctx, &walletrpc.YedTxid{Txid: exampleTxid})
	if st, _ := status.FromError(err); st.Code() != codes.ResourceExhausted {
		t.Fatalf("light calls past the budget: want RESOURCE_EXHAUSTED, got %v", err)
	}
}

// TestRateLimitRawTxCost (audit 06/L-2): ValidateRawTransaction costs one heavy token per
// started 200 kB of body, so a 2 MB validate takes ten and a small one takes one.
func TestRateLimitRawTxCost(t *testing.T) {
	for n, want := range map[int]float64{0: 1, 1: 1, rawTxCostUnit: 1, rawTxCostUnit + 1: 2, 394000: 2,
		maxRawTxBytes: 10, maxRawTxBytes + 1: 10} {
		if got := rawTxCost(&walletrpc.RawTransaction{Data: make([]byte, n)}); got != want {
			t.Errorf("rawTxCost(%d bytes) = %v, want %v", n, got, want)
		}
	}
	if got := rawTxCost(nil); got != 1 {
		t.Errorf("rawTxCost(nil) = %v, want 1", got)
	}
	svc, node := newService(t)
	now := time.Unix(1700000000, 0)
	svc.limiter = newRateLimiter(DefaultRateBurst, time.Hour)
	svc.limiter.now = func() time.Time { return now }
	ctx := peerCtx(net.IPv4(10, 0, 0, 1))
	big := &walletrpc.RawTransaction{Data: make([]byte, maxRawTxBytes)}
	for i := 0; i < DefaultRateBurst/10; i++ {
		if _, err := svc.ValidateRawTransaction(ctx, big); err != nil {
			t.Fatalf("2 MB validate %d: %v", i, err)
		}
	}
	calls := len(node.calls)
	_, err := svc.ValidateRawTransaction(ctx, &walletrpc.RawTransaction{Data: []byte{0xde, 0xad}})
	if st, _ := status.FromError(err); st.Code() != codes.ResourceExhausted || len(node.calls) != calls {
		t.Fatalf("after %d 2 MB validates the bucket must be empty: got %v", DefaultRateBurst/10, err)
	}
}

// TestRateLimitPeerKey (audit E-2): a client-set x-real-ip / x-forwarded-for header is ignored
// unless the connection comes from a trusted proxy network; "unknown" peers share one bucket.
func TestRateLimitPeerKey(t *testing.T) {
	svc, _ := newService(t)
	conn := &peer.Peer{Addr: &net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 5}}
	forged := metadata.NewIncomingContext(peer.NewContext(context.Background(), conn),
		metadata.Pairs("x-real-ip", "10.0.0.2", "x-forwarded-for", "10.0.0.3, 10.0.0.4"))
	if got := svc.limiter.peerKey(forged); got != "203.0.113.9" {
		t.Fatalf("without a trusted proxy the header must be ignored: got %q", got)
	}
	if err := svc.TrustProxies([]string{"203.0.113.0/24", "::1/128"}); err != nil {
		t.Fatal(err)
	}
	if got := svc.limiter.peerKey(forged); got != "10.0.0.2" {
		t.Fatalf("from a trusted proxy x-real-ip is the peer: got %q", got)
	}
	xff := metadata.NewIncomingContext(peer.NewContext(context.Background(), conn), metadata.Pairs("x-forwarded-for", " 10.0.0.3 , 10.0.0.4"))
	if got := svc.limiter.peerKey(xff); got != "10.0.0.3" {
		t.Fatalf("x-forwarded-for's first entry: got %q", got)
	}
	untrusted := metadata.NewIncomingContext(peerCtx(net.IPv4(198, 51, 100, 1)), metadata.Pairs("x-real-ip", "10.0.0.2"))
	if got := svc.limiter.peerKey(untrusted); got != "198.51.100.1" {
		t.Fatalf("a header from outside the trusted networks: got %q", got)
	}
	if got := svc.limiter.peerKey(context.Background()); got != "unknown" {
		t.Fatalf("no peer: got %q", got)
	}
	if err := svc.TrustProxies([]string{"not-a-cidr"}); err == nil {
		t.Fatal("a malformed --trusted-proxy-cidr must be refused")
	}
	// The limiter is really keyed on that: a forged header does not refill the bucket.
	svc.limiter = newRateLimiter(1, time.Hour)
	if !svc.limiter.allow(svc.limiter.peerKey(untrusted), yedCostHeavy) {
		t.Fatal("first call")
	}
	rotated := metadata.NewIncomingContext(peerCtx(net.IPv4(198, 51, 100, 1)), metadata.Pairs("x-real-ip", "10.9.9.9"))
	if svc.limiter.allow(svc.limiter.peerKey(rotated), yedCostHeavy) {
		t.Fatal("rotating x-real-ip must not yield a fresh bucket")
	}
}

// TestRateLimitMapBounded (audit E-2): the peer map never exceeds its bound; refilled buckets
// go first, then the least recently seen peer.
func TestRateLimitMapBounded(t *testing.T) {
	r := newRateLimiter(2, time.Second)
	now := time.Unix(1700000000, 0)
	r.now = func() time.Time { return now }
	r.maxPeers = 4
	for i := 0; i < 4; i++ {
		r.allow(string(rune('a'+i)), yedCostHeavy)
		now = now.Add(time.Millisecond)
	}
	r.allow("e", yedCostHeavy) // full: every peer live, so the oldest ("a") goes
	if len(r.peers) != 4 || r.peers["a"] != nil || r.peers["e"] == nil {
		t.Fatalf("eviction of the least recently seen peer: %d peers, a=%v e=%v", len(r.peers), r.peers["a"], r.peers["e"])
	}
	now = now.Add(3 * time.Second) // burst*interval: every bucket has refilled
	r.allow("f", yedCostHeavy)
	if len(r.peers) != 1 || r.peers["f"] == nil {
		t.Fatalf("refilled buckets are swept when the map is full: %d peers", len(r.peers))
	}
	// A hot peer keeps its (empty) bucket while strangers come and go.
	r.allow("f", yedCostHeavy)
	if r.allow("f", yedCostHeavy) {
		t.Fatal("f's bucket should be empty")
	}
	for i := 0; i < 20; i++ {
		now = now.Add(time.Millisecond)
		r.allow(string(rune('g'+i)), yedCostHeavy)
		r.allow("f", yedCostHeavy) // still refused, still live
	}
	if len(r.peers) > 4 {
		t.Fatalf("map grew past the bound: %d", len(r.peers))
	}
	if r.peers["f"] == nil || r.allow("f", yedCostHeavy) {
		t.Fatal("the hot peer's empty bucket was lost to strangers")
	}
}

// TestCallYedDeadlineAndInFlight (audit E-3, E-4): a call ends with the handler's context even
// though the node call cannot be cancelled; past the in-flight bound a call that cannot queue is
// RESOURCE_EXHAUSTED; a slot is freed when the node finally answers.
func TestCallYedDeadlineAndInFlight(t *testing.T) {
	release := make(chan struct{})
	var started sync.WaitGroup
	previous := common.RawRequest
	common.RawRequest = func(method string, params []json.RawMessage) (json.RawMessage, error) {
		started.Done()
		<-release
		return json.RawMessage(`{"height":1}`), nil
	}
	t.Cleanup(func() { common.RawRequest = previous; common.SetYedMaxInFlight(common.DefaultYedMaxInFlight) })
	common.SetYedMaxInFlight(1)

	started.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := common.CallYed(ctx, "yed_getinfo")
	if st, _ := status.FromError(err); st.Code() != codes.DeadlineExceeded || time.Since(start) > time.Second {
		t.Fatalf("want DEADLINE_EXCEEDED promptly, got %v after %v", err, time.Since(start))
	}
	started.Wait() // the node call is still running and holds the one slot
	_, err = common.CallYed(context.Background(), "yed_getstats")
	if st, _ := status.FromError(err); st.Code() != codes.ResourceExhausted {
		t.Fatalf("past the in-flight bound: want RESOURCE_EXHAUSTED, got %v", err)
	}
	close(release) // the node answers; the slot comes back
	started.Add(1)
	if _, err := common.CallYed(context.Background(), "yed_getstats"); err != nil {
		t.Fatalf("after the slot is freed: %v", err)
	}
}

// TestListVaultsStatusAndCount (audit E-5): the status filter is checked against the contract's
// enum before the node is called, and count defaults to the node's own 100.
func TestListVaultsStatusAndCount(t *testing.T) {
	svc, node := newService(t)
	err := svc.ListVaults(&walletrpc.YedVaultFilter{Status: strings.Repeat("x", 1<<16)}, &vaultStream{})
	if st, _ := status.FromError(err); st.Code() != codes.InvalidArgument || len(node.calls) != 0 {
		t.Fatalf("garbage status: want INVALID_ARGUMENT without a node call, got %v %v", err, node.calls)
	}
	if err := svc.ListVaults(&walletrpc.YedVaultFilter{Status: "VOID", Skip: 5}, &vaultStream{}); err != nil {
		t.Fatal(err)
	}
	if got := string(node.params["yed_listvaults"][1]); got != "100" {
		t.Fatalf("count=0 with skip must ask for the node's default 100, got %s", got)
	}
}

// TestTipAnswersCached (audit E-3): the parameterless per-tip answers are served from one node
// call for yedCacheTTL; a height-specific GetPrice is not cached.
func TestTipAnswersCached(t *testing.T) {
	svc, node := newService(t)
	now := time.Unix(1700000000, 0)
	svc.now = func() time.Time { return now }
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := svc.GetPrice(ctx, &walletrpc.HeightFilter{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(node.calls) != 1 {
		t.Fatalf("three GetPrice at the tip must be one node call, got %v", node.calls)
	}
	if _, err := svc.GetPrice(ctx, &walletrpc.HeightFilter{Height: 5}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(yedCacheTTL)
	if _, err := svc.GetPrice(ctx, &walletrpc.HeightFilter{}); err != nil {
		t.Fatal(err)
	}
	if len(node.calls) != 3 {
		t.Fatalf("a height-specific call and an expired entry each reach the node: %v", node.calls)
	}
}

// TestTaddrOfRejectsLongGarbageCheaply (audit E-1): the YED mapping must refuse an oversized or
// non-YED string before base58-decoding it (the decode is quadratic in the length), so the
// taddr RPCs stay as cheap as the baseline's regex made them; and such an address never reaches
// the node through GetTaddressBalance.
func TestTaddrOfRejectsLongGarbageCheaply(t *testing.T) {
	_, node := newService(t)
	YellowbackAddresses = true
	defer func() { YellowbackAddresses = false }()
	garbage := "y" + strings.Repeat("z", 1<<20)
	start := time.Now()
	if got, err := taddrOf(garbage); err != nil || got != garbage {
		t.Fatalf("garbage must pass through unchanged")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("taddrOf on 1 MB took %v, want < 50ms (the decode ran before the length check)", elapsed)
	}
	for _, bad := range []string{garbage, "yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ijX", "yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9i", "xr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij"} {
		if got, ok := yedToTransparent(bad); ok {
			t.Errorf("%.40q must not convert, got %q", bad, got)
		}
	}
	if _, err := getTaddressBalanceZcashdRpc([]string{garbage}); err == nil || err.Error() != "Invalid address" {
		t.Fatalf("GetTaddressBalance must reject with the baseline regex, got %v", err)
	}
	if len(node.calls) != 0 {
		t.Fatalf("the node was called for a garbage address: %v", node.calls)
	}
}

// TestGetChainInfo: the stock getblockchaininfo reaches the client as the two branch ids (the
// frozen GetLightdInfo carries chaintip only; x402 X-F71), the upgrades sorted, Sapling's height.
func TestGetChainInfo(t *testing.T) {
	svc, node := newService(t)
	ctx := context.Background()
	got, err := svc.GetChainInfo(ctx, &walletrpc.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	if got.ChainName != "regtest" || got.BlockHeight != 232 || got.BestBlockHash[:8] != "0a27ab27" {
		t.Errorf("chain fields: %+v", got)
	}
	if got.ConsensusBranchId != "19bd2d2f" || got.NextBlockBranchId != "6d5b7a31" {
		t.Errorf("branch ids: tip %q next %q", got.ConsensusBranchId, got.NextBlockBranchId)
	}
	if got.SaplingActivationHeight != 1 {
		t.Errorf("saplingActivationHeight = %d", got.SaplingActivationHeight)
	}
	var order []string
	for _, u := range got.Upgrades {
		order = append(order, u.BranchId)
	}
	// height 1 ids in lexical order, then the pending two at 233: PQREADY before Vault
	if want := []string{"19bd2d2f", "374d694f", "5ba81b19", "66314da3", "76b809bb", "8e471bd6", "50515231", "6d5b7a31"}; !reflect.DeepEqual(order, want) {
		t.Errorf("upgrades order = %v, want %v", order, want)
	}
	if pq := got.Upgrades[6]; pq.Name != "PQReady" || pq.Status != "pending" || pq.ActivationHeight != 233 {
		t.Errorf("pending PQREADY: %+v", pq)
	}
	if last := got.Upgrades[7]; last.Name != "Vault" || last.Status != "pending" || last.ActivationHeight != 233 {
		t.Errorf("pending upgrade: %+v", last)
	}
	if p := node.params["getblockchaininfo"]; len(p) != 0 {
		t.Errorf("getblockchaininfo must take no params, sent %s", p)
	}
	// Cached like the other per-tip answers: a second call within the TTL makes no node call.
	n := len(node.calls)
	if _, err := svc.GetChainInfo(ctx, &walletrpc.Empty{}); err != nil || len(node.calls) != n {
		t.Errorf("second GetChainInfo: err %v, node calls %d -> %d", err, n, len(node.calls))
	}
	// A node answer without the consensus object is INTERNAL, not a silent empty id.
	svc.cache = map[string]cacheEntry{}
	prev := common.RawRequest
	common.RawRequest = func(method string, params []json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"chain":"regtest","blocks":1}`), nil
	}
	_, err = svc.GetChainInfo(ctx, &walletrpc.Empty{})
	common.RawRequest = prev
	if st, _ := status.FromError(err); st.Code() != codes.Internal {
		t.Errorf("missing consensus ids: want INTERNAL, got %v", err)
	}
}

// TestStockAllowListIsSeparate: getblockchaininfo is reachable through CallYed, no other stock
// RPC is, and StockMethods holds nothing a yed_* list should.
func TestStockAllowListIsSeparate(t *testing.T) {
	node := newFakeNode(t)
	install(t, node)
	if _, err := common.CallYed(context.Background(), "getblockchaininfo"); err != nil {
		t.Fatalf("getblockchaininfo: %v", err)
	}
	for _, m := range []string{"getblock", "getinfo", "z_gettreestate", "sendrawtransaction", "stop"} {
		_, err := common.CallYed(context.Background(), m)
		if st, _ := status.FromError(err); st.Code() != codes.Internal {
			t.Errorf("%s must be refused: %v", m, err)
		}
	}
	for m := range common.StockMethods {
		if strings.HasPrefix(m, "yed_") || common.YedMethods[m] {
			t.Errorf("%s belongs in YedMethods, not StockMethods", m)
		}
	}
	if len(node.calls) != 1 {
		t.Errorf("node calls = %v, want only getblockchaininfo", node.calls)
	}
}

// TestUnaryInfoInTerm: rpcversion 6's yed_getinfo.params additions (in-term plan section 4.1, IT-7 / IT-9)
// reach the client: inTermClaims, claimThresholdBps, the per-class early-redeem fee (top level and per
// class row) and sigmaMultMaxBps.
func TestUnaryInfoInTerm(t *testing.T) {
	svc, _ := newService(t)
	info, err := svc.GetYellowbackInfo(context.Background(), &walletrpc.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	p := info.GetParams()
	if !common.RPCVersionAccepted(info.GetRpcversion()) || !p.GetInTermClaims() || p.GetClaimThresholdBps() != 12500 || p.GetSigmaMultMaxBps() != 10000 {
		t.Errorf("in-term params not passed through: rpcversion %d params %+v", info.GetRpcversion(), p)
	}
	if fees := p.GetEarlyRedeemFeeBps(); len(fees) != 3 || fees[0] != 500 || fees[1] != 250 || fees[2] != 100 {
		t.Errorf("earlyRedeemFeeBps = %v, want [500 250 100]", fees)
	}
	if cl := p.GetClasses(); len(cl) == 0 || cl[0].GetEarlyRedeemFeeBps() != 500 {
		t.Errorf("classes[0].earlyRedeemFeeBps not passed through: %+v", cl)
	}
}

// TestStreamingClaimableInTerm: rpcversion 6's yed_listclaimable lists in-term rows, claimable or not;
// a claimable=false row (above the threshold) keeps its underwaterAt and lockHeight. The contract's
// example row is claimable=true, so the fake node adds a second row that is not.
func TestStreamingClaimableInTerm(t *testing.T) {
	svc, node := newService(t)
	var rows []map[string]interface{}
	if err := json.Unmarshal(node.contract.returns(t, "yed_listclaimable"), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("contract yed_listclaimable: %v", err)
	}
	above := map[string]interface{}{}
	for k, v := range rows[0] {
		above[k] = v
	}
	above["claimable"], above["claimPath"], above["underwaterAt"] = false, "", 123456
	rows = append(rows, above)
	encoded, _ := json.Marshal(map[string]interface{}{"returns": rows})
	node.contract["yed_listclaimable"] = encoded
	cs := &claimableStream{}
	if err := svc.ListClaimable(&walletrpc.Empty{}, cs); err != nil {
		t.Fatal(err)
	}
	if len(cs.rows) != 2 {
		t.Fatalf("streamed %d rows, want 2", len(cs.rows))
	}
	first, second := cs.rows[0].(*walletrpc.YedClaimable), cs.rows[1].(*walletrpc.YedClaimable)
	if !first.GetClaimable() || first.GetLockHeight() != 377 {
		t.Errorf("claimable row: %+v", first)
	}
	if second.GetClaimable() || second.GetUnderwaterAt() != 123456 || second.GetLockHeight() != 377 || second.GetClaimPath() != "" {
		t.Errorf("claimable=false row: %+v", second)
	}
}

// ---- rpcversion 7: post-quantum vault owners (docs/plans/yellowback-quantum-spec.md section 6.2) ----

// TestUnaryInfoPQ: yed_getinfo.params.pq (the owner schemes, the Falcon activation and the node's
// size-priced fee rate) and attest.mintPayloadVersion reach the client.
func TestUnaryInfoPQ(t *testing.T) {
	svc, _ := newService(t)
	ctx := context.Background()
	info, err := svc.GetYellowbackInfo(ctx, &walletrpc.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	pq := info.GetParams().GetPq()
	if !common.RPCVersionAccepted(info.GetRpcversion()) || common.KnownRPCVersion != 14 || common.MinRPCVersion != 9 || pq == nil {
		t.Fatalf("rpcversion %d (server knows %d), pq %+v", info.GetRpcversion(), common.KnownRPCVersion, pq)
	}
	if s := pq.GetSchemes(); len(s) != 1 || s[0] != 1 || pq.GetFalconActive() || pq.GetFalconHeight() != -1 || pq.GetFeeRateZatPerKB() != 100 {
		t.Errorf("params.pq = %+v, want schemes [1], Falcon inactive at -1, 100 zat/kB", pq)
	}
	if a := info.GetParams().GetAttest(); a.GetMintPayloadVersion() != 4 || a.GetPayloadVersion() != 3 {
		t.Errorf("attest payload versions: mint %d, others %d; want 4 and 3", a.GetMintPayloadVersion(), a.GetPayloadVersion())
	}
	// Falcon active: the contract example cannot show it, so a fresh fake node answers it (a fresh
	// service too: the first answer is in the service's short-lived cache).
	svc, node := newService(t)
	var raw map[string]interface{}
	if err := json.Unmarshal(node.contract.returns(t, "yed_getinfo"), &raw); err != nil {
		t.Fatal(err)
	}
	raw["params"].(map[string]interface{})["pq"] = map[string]interface{}{"schemes": []int{1, 2}, "falconActive": true, "falconHeight": 250, "feeRateZatPerKB": 300}
	encoded, _ := json.Marshal(map[string]interface{}{"returns": raw})
	node.contract["yed_getinfo"] = encoded
	info, err = svc.GetYellowbackInfo(ctx, &walletrpc.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	if pq := info.GetParams().GetPq(); len(pq.GetSchemes()) != 2 || pq.GetSchemes()[1] != 2 || !pq.GetFalconActive() || pq.GetFalconHeight() != 250 || pq.GetFeeRateZatPerKB() != 300 {
		t.Errorf("Falcon-active params.pq = %+v", pq)
	}
}

// TestUnaryOwnerFieldsPQ: the post-quantum owner (scheme, 32-byte key hash) reaches the client on
// yed_decodepayload (a MINT, payload version 4), yed_getvault and yed_listvaults; the EC owner
// fields of rpcversion 6 are gone from the messages (their numbers reserved).
func TestUnaryOwnerFieldsPQ(t *testing.T) {
	svc, _ := newService(t)
	ctx := context.Background()
	const hash = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
	p, err := svc.DecodePayload(ctx, &walletrpc.YedHex{Hex: "59420401"})
	if err != nil {
		t.Fatal(err)
	}
	if p.GetVersion() != 4 || p.GetOwnerScheme() != 1 || p.GetOwnerHash() != hash {
		t.Errorf("yed_decodepayload: version %d owner %d/%s", p.GetVersion(), p.GetOwnerScheme(), p.GetOwnerHash())
	}
	v, err := svc.GetVault(ctx, &walletrpc.YedTxid{Txid: exampleTxid})
	if err != nil {
		t.Fatal(err)
	}
	if v.GetOwnerScheme() != 1 || v.GetOwnerHash() != hash || v.GetOwnerAddress() == "" {
		t.Errorf("yed_getvault owner: %d/%s/%s", v.GetOwnerScheme(), v.GetOwnerHash(), v.GetOwnerAddress())
	}
	vs := &vaultStream{}
	if err := svc.ListVaults(&walletrpc.YedVaultFilter{}, vs); err != nil || len(vs.rows) == 0 {
		t.Fatalf("yed_listvaults: %v", err)
	}
	if row := vs.rows[0].(*walletrpc.YedVault); row.GetOwnerScheme() != 1 || row.GetOwnerHash() != hash {
		t.Errorf("yed_listvaults owner: %d/%s", row.GetOwnerScheme(), row.GetOwnerHash())
	}
	for _, msg := range []interface{}{p, v, vs.rows[0]} {
		for _, gone := range []string{"ownerPubKey", "ownerKeyId"} {
			if _, ok := declaredFields(msg)[gone]; ok {
				t.Errorf("%T still declares %s", msg, gone)
			}
		}
	}
}

// TestGetAddressTokensPQ: GetAddressTokens takes the 53-character post-quantum YED address (the one
// address RPC that does: yed_listtokens resolves either form) and hands it to the node unchanged.
func TestGetAddressTokensPQ(t *testing.T) {
	svc, node := newService(t)
	addrs := append([]string{"yr9L2hEfNDjpRnbHcY14f9b3coWbKdBD9ij"}, pqAddressVectors[4:]...)
	if err := svc.GetAddressTokens(&walletrpc.YedAddressList{Addresses: addrs}, &tokenStream{}); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(addrs)
	if p := node.params["yed_listtokens"]; len(p) != 1 || string(p[0]) != string(want) {
		t.Errorf("yed_listtokens params = %s, want %s", p, want)
	}
}

// ---- rpcversion 8: the fee structure (docs/plans/yellowback-quantum-fees-spec.md section 3.4) ----

// TestUnaryInfoFees: yed_getinfo.params.fees (the protocol bands, the network fee rates at the
// attested price and the Yellowback fee cap), maxMintCents and supplyCap reach the client; the flat
// feeMinZat / feeBps are gone from the message (their numbers reserved).
func TestUnaryInfoFees(t *testing.T) {
	svc, _ := newService(t)
	info, err := svc.GetYellowbackInfo(context.Background(), &walletrpc.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	p := info.GetParams()
	if !common.RPCVersionAccepted(info.GetRpcversion()) || p.GetMaxMintCents() != 10000000 {
		t.Fatalf("rpcversion %d, maxMintCents %d", info.GetRpcversion(), p.GetMaxMintCents())
	}
	f := p.GetFees()
	bands := f.GetProtocol().GetBands()
	if len(bands) != 3 || bands[0].GetUptoCents() != 100000 || bands[0].GetBps() != 100 || bands[2].GetUptoCents() != 0 || bands[2].GetBps() != 10 ||
		f.GetProtocol().GetFloorCents() != 100 || f.GetProtocol().GetPriceSource() != "pMint" || len(f.GetEarlyRedeemFeeBps()) != 3 {
		t.Errorf("params.fees.protocol = %+v, earlyRedeemFeeBps %v", f.GetProtocol(), f.GetEarlyRedeemFeeBps())
	}
	n := f.GetNetwork()
	if n.GetPriceMicroUsd() <= 0 || n.GetPriceSource() != "tip" || n.GetPlain().GetUsdPerKBMicro() != 20000 || n.GetYellowback().GetUsdPerKBMicro() != 50000 ||
		n.GetPlain().GetZatPerKB() <= 0 || n.GetYellowback().GetZatPerKB() <= n.GetPlain().GetZatPerKB() ||
		n.GetYellowback().GetMaxTxFeeCeilingZat() <= 0 || n.GetYellowback().GetMaxTxFeeZat() <= 0 || n.GetFloorZatPerKB() != 5000 || n.GetMaxTxFeeZat() <= 0 {
		t.Errorf("params.fees.network = %+v", n)
	}
	if sc := p.GetSupplyCap(); sc.GetCirculatingZat() <= 0 || sc.GetMaxVaultShareBps() != 1000 || sc.GetVaultShareFloorCents() != 1000000 {
		t.Errorf("params.supplyCap = %+v", sc)
	}
	for _, gone := range []string{"feeMinZat", "feeBps"} {
		if _, ok := declaredFields(p)[gone]; ok {
			t.Errorf("YellowbackParams still declares %s", gone)
		}
	}
}

// TestFeeQueriesV8: EstimateFee sends <mintedCents> [priceMicroUsd] and returns the dollar fee, the
// price and the attestor share; GetFeePayee sends <refHeight> [selectorHex] (no collateralZat) and
// its answer carries no feeZat; every vault row carries pMint.
func TestFeeQueriesV8(t *testing.T) {
	svc, node := newService(t)
	ctx := context.Background()
	est, err := svc.EstimateFee(ctx, &walletrpc.YedFeeQuery{MintedCents: 100000})
	if err != nil {
		t.Fatal(err)
	}
	if p := node.params["yed_estimatefee"]; len(p) != 1 || string(p[0]) != "100000" {
		t.Errorf("yed_estimatefee params = %s, want [100000]", p)
	}
	if est.GetFeeCents() <= 0 || est.GetFeeZat() <= 0 || est.GetPMint() <= 0 || est.GetAttestFeeZat() <= 0 {
		t.Errorf("yed_estimatefee = %+v", est)
	}
	if _, err := svc.EstimateFee(ctx, &walletrpc.YedFeeQuery{MintedCents: 250000, PriceMicroUsd: 18000}); err != nil {
		t.Fatal(err)
	}
	if p := node.params["yed_estimatefee"]; len(p) != 2 || string(p[0]) != "250000" || string(p[1]) != "18000" {
		t.Errorf("yed_estimatefee params = %s, want [250000 18000]", p)
	}
	if _, err := svc.GetFeePayee(ctx, &walletrpc.YedPayeeQuery{RefHeight: 329, SelectorHex: "ab"}); err != nil {
		t.Fatal(err)
	}
	if p := node.params["yed_getfeepayee"]; len(p) != 2 || string(p[0]) != "329" || string(p[1]) != `"ab"` {
		t.Errorf("yed_getfeepayee params = %s, want [329 \"ab\"]", p)
	}
	if _, ok := declaredFields(&walletrpc.YedPayee{})["feeZat"]; ok {
		t.Error("YedPayee still declares feeZat")
	}
	v, err := svc.GetVault(ctx, &walletrpc.YedTxid{Txid: exampleTxid})
	if err != nil || v.GetPMint() <= 0 {
		t.Errorf("yed_getvault pMint = %d (%v)", v.GetPMint(), err)
	}
	ce, err := svc.EstimateCollateral(ctx, &walletrpc.YedMintQuery{Cents: 100000, LockBlocks: 48})
	if err != nil || ce.GetProtocolFeeCents() <= 0 || ce.GetProtocolFeeZat() <= 0 {
		t.Errorf("yed_estimatecollateral protocol fee = %d cents / %d zat (%v)", ce.GetProtocolFeeCents(), ce.GetProtocolFeeZat(), err)
	}
}

// TestVaultCancelLimitFields (the per-vault cancel limit, CAN-2 / CAN-3): cancelCount, cancelsRequired,
// cancelQuietUntil and heldResiduals reach the client from yed_getvault and every yed_listvaults row.
// The contract example is a never-cancelled vault (0, 1, null, no heldResiduals), so the fake node
// answers a vault cancelled twice inside the quiet period, holding one residual; the node's null
// cancelQuietUntil is 0 on the wire.
func TestVaultCancelLimitFields(t *testing.T) {
	svc, node := newService(t)
	ctx := context.Background()
	var vault map[string]interface{}
	if err := json.Unmarshal(node.contract.returns(t, "yed_getvault"), &vault); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"cancelCount", "cancelsRequired", "cancelQuietUntil"} {
		if _, ok := vault[k]; !ok {
			t.Fatalf("contract yed_getvault has no %s (the cancel-limit design)", k)
		}
	}
	never, err := svc.GetVault(ctx, &walletrpc.YedTxid{Txid: exampleTxid})
	if err != nil || never.GetCancelCount() != 0 || never.GetCancelsRequired() != 1 || never.GetCancelQuietUntil() != 0 || len(never.GetHeldResiduals()) != 0 ||
		never.GetRefundHolder() != "" {
		t.Fatalf("never-cancelled vault: %+v (%v)", never, err)
	}
	vault["cancelCount"] = 2
	vault["cancelsRequired"] = 3
	vault["cancelQuietUntil"] = 8512
	held := "c1a1c1a1c1a1c1a1c1a1c1a1c1a1c1a1c1a1c1a1c1a1c1a1c1a1c1a1c1a1c1a1"
	vault["heldResiduals"] = []interface{}{map[string]interface{}{"txid": held, "vout": 1}}
	vault["status"] = "CLAIMING"
	vault["refundHolder"] = "76a914a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d488ac"
	one, _ := json.Marshal(map[string]interface{}{"returns": vault})
	rows, _ := json.Marshal(map[string]interface{}{"returns": []interface{}{vault}})
	node.contract["yed_getvault"] = one
	node.contract["yed_listvaults"] = rows
	check := func(where string, v *walletrpc.YedVault) {
		t.Helper()
		h := v.GetHeldResiduals()
		if v.GetCancelCount() != 2 || v.GetCancelsRequired() != 3 || v.GetCancelQuietUntil() != 8512 ||
			len(h) != 1 || h[0].GetTxid() != held || h[0].GetVout() != 1 ||
			v.GetRefundHolder() != "76a914a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d488ac" {
			t.Errorf("%s: cancel-limit fields not passed through: %+v", where, v)
		}
	}
	got, err := svc.GetVault(ctx, &walletrpc.YedTxid{Txid: exampleTxid})
	if err != nil {
		t.Fatal(err)
	}
	check("GetVault", got)
	vs := &vaultStream{}
	if err := svc.ListVaults(&walletrpc.YedVaultFilter{}, vs); err != nil || len(vs.rows) != 1 {
		t.Fatalf("ListVaults: %d rows (%v)", len(vs.rows), err)
	}
	check("ListVaults", vs.rows[0].(*walletrpc.YedVault))
}

// TestClaimableCancelLimitFields (CAN-2 on yed_listclaimable): each ListClaimable row carries the vault's
// cancelCount, cancelsRequired and cancelQuietUntil, so a claimant sees before it claims how many attestors a
// cancel would need. The contract row is a never-cancelled vault (0, 1, null -> 0); a cancelled one passes too.
func TestClaimableCancelLimitFields(t *testing.T) {
	svc, node := newService(t)
	var rows []map[string]interface{}
	if err := json.Unmarshal(node.contract.returns(t, "yed_listclaimable"), &rows); err != nil || len(rows) == 0 {
		t.Fatalf("contract yed_listclaimable: %v", err)
	}
	for _, k := range []string{"cancelCount", "cancelsRequired", "cancelQuietUntil"} {
		if _, ok := rows[0][k]; !ok {
			t.Fatalf("contract yed_listclaimable has no %s (the cancel-limit design)", k)
		}
	}
	cancelled := map[string]interface{}{}
	for k, v := range rows[0] {
		cancelled[k] = v
	}
	cancelled["vault"] = strings.Repeat("ab", 32) + ":0"
	cancelled["cancelCount"] = 1
	cancelled["cancelsRequired"] = 2
	cancelled["cancelQuietUntil"] = 8100
	encoded, _ := json.Marshal(map[string]interface{}{"returns": []interface{}{rows[0], cancelled}})
	node.contract["yed_listclaimable"] = encoded
	cs := &claimableStream{}
	if err := svc.ListClaimable(&walletrpc.Empty{}, cs); err != nil || len(cs.rows) != 2 {
		t.Fatalf("ListClaimable: %d rows (%v)", len(cs.rows), err)
	}
	a, b := cs.rows[0].(*walletrpc.YedClaimable), cs.rows[1].(*walletrpc.YedClaimable)
	if a.GetCancelCount() != 0 || a.GetCancelsRequired() != 1 || a.GetCancelQuietUntil() != 0 {
		t.Errorf("never-cancelled row: %+v", a)
	}
	if b.GetCancelCount() != 1 || b.GetCancelsRequired() != 2 || b.GetCancelQuietUntil() != 8100 {
		t.Errorf("cancelled row: %+v", b)
	}
}

// TestVaultSpendPendingFields (cf. DigiByte v9.26.7 00136af6, a pending redemption told apart before coin
// selection): the node's spendPending / spendTxid on yed_getvault and every yed_listvaults row reach the client.
// A node that predates the fields omits the keys, which reads as false / "" (the contract example today); a vault
// whose outpoint a mempool transaction spends passes both through.
func TestVaultSpendPendingFields(t *testing.T) {
	svc, node := newService(t)
	ctx := context.Background()
	var vault map[string]interface{}
	if err := json.Unmarshal(node.contract.returns(t, "yed_getvault"), &vault); err != nil {
		t.Fatal(err)
	}
	delete(vault, "spendPending")
	delete(vault, "spendTxid")
	put := func(v map[string]interface{}) {
		one, _ := json.Marshal(map[string]interface{}{"returns": v})
		rows, _ := json.Marshal(map[string]interface{}{"returns": []interface{}{v}})
		node.contract["yed_getvault"] = one
		node.contract["yed_listvaults"] = rows
	}
	put(vault)
	absent, err := svc.GetVault(ctx, &walletrpc.YedTxid{Txid: exampleTxid})
	if err != nil || absent.GetSpendPending() || absent.GetSpendTxid() != "" {
		t.Fatalf("node without the fields: spendPending=%v spendTxid=%q (%v)", absent.GetSpendPending(), absent.GetSpendTxid(), err)
	}
	spender := strings.Repeat("5e", 32)
	vault["spendPending"] = true
	vault["spendTxid"] = spender
	put(vault)
	check := func(where string, v *walletrpc.YedVault) {
		t.Helper()
		if !v.GetSpendPending() || v.GetSpendTxid() != spender {
			t.Errorf("%s: pending spend not passed through: spendPending=%v spendTxid=%q", where, v.GetSpendPending(), v.GetSpendTxid())
		}
	}
	got, err := svc.GetVault(ctx, &walletrpc.YedTxid{Txid: exampleTxid})
	if err != nil {
		t.Fatal(err)
	}
	check("GetVault", got)
	vs := &vaultStream{}
	if err := svc.ListVaults(&walletrpc.YedVaultFilter{}, vs); err != nil || len(vs.rows) != 1 {
		t.Fatalf("ListVaults: %d rows (%v)", len(vs.rows), err)
	}
	check("ListVaults", vs.rows[0].(*walletrpc.YedVault))
}

// TestCollateralMintBlockedFields (cf. DigiByte v9.26.7 e18654a3, estimatecollateral's minting_restricted): the
// node's mintBlocked / mintBlockedReason on yed_estimatecollateral reach the client. Absent keys (a node that
// predates them) read as false / ""; a refused mint passes the identifier yed_mint would throw.
func TestCollateralMintBlockedFields(t *testing.T) {
	svc, node := newService(t)
	ctx := context.Background()
	var est map[string]interface{}
	if err := json.Unmarshal(node.contract.returns(t, "yed_estimatecollateral"), &est); err != nil {
		t.Fatal(err)
	}
	delete(est, "mintBlocked")
	delete(est, "mintBlockedReason")
	put := func(v map[string]interface{}) {
		one, _ := json.Marshal(map[string]interface{}{"returns": v})
		node.contract["yed_estimatecollateral"] = one
	}
	q := &walletrpc.YedMintQuery{Cents: 100000, LockBlocks: 48}
	put(est)
	absent, err := svc.EstimateCollateral(ctx, q)
	if err != nil || absent.GetMintBlocked() || absent.GetMintBlockedReason() != "" {
		t.Fatalf("node without the fields: mintBlocked=%v reason=%q (%v)", absent.GetMintBlocked(), absent.GetMintBlockedReason(), err)
	}
	est["mintBlocked"] = true
	est["mintBlockedReason"] = "mintpol-global-ratio"
	put(est)
	got, err := svc.EstimateCollateral(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if !got.GetMintBlocked() || got.GetMintBlockedReason() != "mintpol-global-ratio" {
		t.Errorf("mint restriction not passed through: mintBlocked=%v reason=%q", got.GetMintBlocked(), got.GetMintBlockedReason())
	}
	if got.GetRequiredZat() != absent.GetRequiredZat() {
		t.Errorf("the restriction changed the estimate: requiredZat %d, want %d", got.GetRequiredZat(), absent.GetRequiredZat())
	}
}

// TestDecodePayloadRawTransaction: a raw transaction (above the 520-byte payload bound) is forwarded, costs what
// ValidateRawTransaction's body would, and the carrier's bundle the node decodes reaches the client (beta4 item 3d:
// the light seat's cancel watcher reads its own attestation inside a claim's bundle).
func TestDecodePayloadRawTransaction(t *testing.T) {
	svc, node := newService(t)
	ctx := context.Background()
	reply := map[string]interface{}{"valid": true, "version": 3, "type": "redeem", "refHeight": 237, "opReturnIndex": 2,
		"bundle": map[string]interface{}{"vin": 1, "hash": strings.Repeat("ab", 32), "version": 1, "count": 1,
			"attestations": []map[string]interface{}{{"seq": 2, "priceMicroUsd": 1600000, "citedHeight": 236,
				"sig": strings.Repeat("cd", 64), "hex": strings.Repeat("ef", 74)}}}}
	encoded, _ := json.Marshal(map[string]interface{}{"returns": reply})
	node.contract["yed_decodepayload"] = encoded
	tx := strings.Repeat("00", 1500)
	p, err := svc.DecodePayload(ctx, &walletrpc.YedHex{Hex: tx})
	if err != nil {
		t.Fatal(err)
	}
	b := p.GetBundle()
	if p.GetOpReturnIndex() != 2 || b.GetVin() != 1 || b.GetCount() != 1 || len(b.GetAttestations()) != 1 ||
		b.GetAttestations()[0].GetSeq() != 2 || b.GetAttestations()[0].GetCitedHeight() != 236 ||
		b.GetAttestations()[0].GetHex() != strings.Repeat("ef", 74) {
		t.Errorf("bundle not carried: %+v", p)
	}
	if _, err := svc.DecodePayload(ctx, &walletrpc.YedHex{Hex: strings.Repeat("00", maxRawTxBytes+1)}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a body past maxRawTxBytes: %v", err)
	}
}
