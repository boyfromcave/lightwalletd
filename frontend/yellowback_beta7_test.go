// Copyright (c) 2026 The Ycash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package frontend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/ioutil"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// beta7VectorsSHA256 is the sha256 of testdata/yellowback/beta7_address_vectors.json, the address
// rows of the Bonsai and multisig master files (its "sources" names them and their hashes).
// ycash-infra's yindex carries the same bytes.
const beta7VectorsSHA256 = "1311150d678e9943f9af271f9ea42ff99dd5191891820bd199c0d7fde026d94a"

type beta7Row struct {
	Network, Form, Hash, Script, Reason, Address string
}

func beta7Vectors(t *testing.T) (valid, invalid []beta7Row) {
	t.Helper()
	data, err := ioutil.ReadFile("../testdata/yellowback/beta7_address_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != beta7VectorsSHA256 {
		t.Fatalf("beta7_address_vectors.json sha256 %x, want %s", sum, beta7VectorsSHA256)
	}
	var f struct{ Valid, Invalid []beta7Row }
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Valid) != 57 || len(f.Invalid) != 30 {
		t.Fatalf("%d valid, %d invalid rows; want 57, 30", len(f.Valid), len(f.Invalid))
	}
	return f.Valid, f.Invalid
}

// TestBeta7AddressVectors: every Bonsai and multisig address decodes to its own network, form and
// hash, is taken by the taddr RPCs unchanged with the Yellowback switch on or off, and is never a YED
// address; every invalid row (ybb…/ybk… and their test forms, truncated, extended, bad checksum,
// unknown version) is refused everywhere.
func TestBeta7AddressVectors(t *testing.T) {
	valid, invalid := beta7Vectors(t)
	defer func() { YellowbackAddresses = false }()
	for _, on := range []bool{false, true} {
		YellowbackAddresses = on
		for _, v := range valid {
			scheme := byte(3)
			if v.Form == "multisig" {
				scheme = pqMultisig
			}
			k, hash, ok := decodePQ(v.Address, v.Address[0])
			if !ok || k != (pqVersion{v.Network, false, scheme}) || hex.EncodeToString(hash) != v.Hash {
				t.Errorf("%s: %+v %x %v, want %s %s %s", v.Address, k, hash, ok, v.Network, v.Form, v.Hash)
				continue
			}
			if again, ok := encodePQ(k, hash); !ok || again != v.Address {
				t.Errorf("%s re-encodes to %q", v.Address, again)
			}
			if got, err := taddrOf(v.Address); err != nil || got != v.Address || checkTaddress(got) != nil {
				t.Errorf("%s: taddrOf = %q %v, checkTaddress %v", v.Address, got, err, checkTaddress(got))
			}
			if isYedPQAddress(v.Address) || !holdsNoYed(v.Address) {
				t.Errorf("%s must not pass as a YED holder", v.Address)
			}
			// No YED form exists, so the mapping can never make one of these.
			k.yed = true
			if a, ok := encodePQ(k, hash); ok {
				t.Errorf("a YED form of %s was encoded: %s", v.Address, a)
			}
		}
		for _, v := range invalid {
			if isPlainPQAddress(v.Address) || isYedPQAddress(v.Address) {
				t.Errorf("%s (%s %s) decoded", v.Address, v.Form, v.Reason)
			}
			if got, err := taddrOf(v.Address); err == nil && checkTaddress(got) == nil {
				t.Errorf("%s (%s %s) passed checkTaddress as %s", v.Address, v.Form, v.Reason, got)
			}
		}
	}
	for _, v := range pqPlainVectors { // the forms of before beta7 still hold YED
		if holdsNoYed(v[0]) || holdsNoYed(v[1]) {
			t.Errorf("%v: scheme 1 and 2 addresses can hold YED", v)
		}
	}
}

// TestBeta7TaddrMethods: a node that knows the address answers; one that does not (a 6.25 node, a
// network without a Bonsai height, another network) answers -5, and every taddr method then fails
// with that error instead of "no coins", for a list with one such address too. A reserved YED form
// never reaches the node.
func TestBeta7TaddrMethods(t *testing.T) {
	valid, _ := beta7Vectors(t)
	previous := common.RawRequest
	defer func() { common.RawRequest = previous }()
	knows, calls := true, 0
	var nodeErr error
	common.RawRequest = func(method string, params []json.RawMessage) (json.RawMessage, error) {
		calls++
		if !knows {
			return nil, nodeErr
		}
		switch method {
		case "getaddressbalance":
			return json.RawMessage(`{"balance":7}`), nil
		case "getaddressutxos":
			var req struct{ Addresses []string }
			if err := json.Unmarshal(params[0], &req); err != nil {
				t.Fatal(err)
			}
			a := req.Addresses[len(req.Addresses)-1]
			for _, v := range valid {
				if v.Address == a {
					return json.RawMessage(`[{"address":"` + a + `","txid":"` + strings.Repeat("ab", 32) + `","outputIndex":1,"script":"` + v.Script + `","satoshis":7,"height":9}]`), nil
				}
			}
			t.Fatalf("unknown address %s", a)
		case "getrawtransaction":
			return json.RawMessage(`{"hex":"0400008085202f8901` + strings.Repeat("cd", 32) + `00000000","height":9}`), nil
		case "getaddresstxids":
			return json.RawMessage(`[]`), nil
		}
		t.Fatalf("unexpected call %s", method)
		return nil, nil
	}
	s := &lwdStreamer{}
	const old = "smFv3B1FhYXS2ZU1e54x9sdLfq7e46YhxVT"
	for _, v := range []beta7Row{valid[0], valid[2], valid[len(valid)-3], valid[len(valid)-1]} {
		list := func() []string { return []string{old, v.Address} }
		methods := map[string]func() error{
			"GetTaddressBalance": func() error {
				b, err := s.GetTaddressBalance(context.Background(), &walletrpc.AddressList{Addresses: list()})
				if err == nil && b.ValueZat != 7 {
					t.Errorf("%s: balance %d", v.Address, b.ValueZat)
				}
				return err
			},
			"GetAddressUtxos": func() error {
				r, err := s.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{Addresses: list()})
				if err == nil && (len(r.AddressUtxos) != 1 || r.AddressUtxos[0].Address != v.Address || hex.EncodeToString(r.AddressUtxos[0].Script) != v.Script) {
					t.Errorf("%s: utxos %v", v.Address, r.AddressUtxos)
				}
				return err
			},
			"GetTaddressTxids": func() error {
				return s.GetTaddressTxids(&walletrpc.TransparentAddressBlockFilter{Address: v.Address, Range: &walletrpc.BlockRange{
					Start: &walletrpc.BlockID{Height: 1}, End: &walletrpc.BlockID{Height: 9}}}, &txidsStream{})
			},
		}
		for name, call := range methods {
			knows = true
			if err := call(); err != nil {
				t.Errorf("%s(%s): %v", name, v.Address, err)
			}
			knows = false
			nodeErr = &btcjson.RPCError{Code: -5, Message: "Invalid address"} // as rpcclient returns it
			if err := call(); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "Invalid address") {
				t.Errorf("%s(%s) on a node that does not know it: %v, want InvalidArgument", name, v.Address, err)
			}
			// Any other error is a failure, not a refusal of the address: it passes unchanged.
			for _, nodeErr = range []error{
				&btcjson.RPCError{Code: -5, Message: "No information available for address"},
				&btcjson.RPCError{Code: -5, Message: "Start or end is outside chain range"},
				&btcjson.RPCError{Code: -28, Message: "Loading block index..."},
				&btcjson.RPCError{Code: -8, Message: "Invalid address"},
				errors.New("dial tcp: connection refused"),
			} {
				if err := call(); err != nodeErr {
					t.Errorf("%s(%s): %v, want the node's error %v unchanged", name, v.Address, err, nodeErr)
				}
			}
		}
	}
	YellowbackAddresses = true
	defer func() { YellowbackAddresses = false }()
	knows, calls = true, 0
	for _, a := range []string{"ybb2ZYmUmPPtWvLNJp8ErVsLmh58YXNMu4guuULMxkzneTVDYxuTa", "yrk4WoEvQujcPTjtg1S6oA64TFCHyLpJBFQsPB67rvmT9TfQgZPLz"} {
		if _, err := s.GetTaddressBalance(context.Background(), &walletrpc.AddressList{Addresses: []string{a}}); err == nil || calls != 0 {
			t.Errorf("%s: %v after %d node calls, want a refusal and none", a, err, calls)
		}
	}
}

type tokensStream struct{ fakeStream }

func (s *tokensStream) Send(m *walletrpc.YedToken) error { return s.fakeStream.Send(m) }

// TestBeta7NoYed: a YED lookup of a Bonsai or multisig address is refused before the node is asked
// (a beta7 node would answer an empty list for a Bonsai address), alone and in a list.
func TestBeta7NoYed(t *testing.T) {
	valid, _ := beta7Vectors(t)
	svc, node := newService(t)
	node.calls = nil
	for _, v := range []beta7Row{valid[2], valid[len(valid)-1]} {
		for _, list := range [][]string{{v.Address}, {"rqf37MAujTiHQadywBQeNWk42bweehqf1UdcCrXg4oAqhqZQhCebM", v.Address}} {
			err := svc.GetAddressTokens(&walletrpc.YedAddressList{Addresses: list}, &tokensStream{})
			if err == nil || !strings.Contains(err.Error(), "cannot hold YED") {
				t.Errorf("GetAddressTokens(%v) = %v, want a refusal", list, err)
			}
		}
	}
	if len(node.calls) != 0 {
		t.Errorf("the node was asked: %v", node.calls)
	}
}

// TestRPCVersionRange: beta7's 15 and a 6.25 node's 14 are served; 8 and 16 are refused.
func TestRPCVersionRange(t *testing.T) {
	for v, want := range map[int64]bool{8: false, 9: true, 14: true, 15: true, 16: false} {
		if common.RPCVersionAccepted(v) != want {
			t.Errorf("RPCVersionAccepted(%d) = %v", v, !want)
		}
	}
}
