// Copyright (c) 2026 The Ycash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package parser

import (
	"encoding/hex"
	"encoding/json"
	"io/ioutil"
	"testing"
)

// TestSharedSpendParses (beta7): in a transaction with a shared post-quantum signature only the
// group's first input carries a scriptSig. The transaction parses to its last byte, and FeeParts
// names every coin it spends, the ones with an empty scriptSig included.
func TestSharedSpendParses(t *testing.T) {
	data, err := ioutil.ReadFile("../testdata/yellowback/beta7_address_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		SharedSpends []struct {
			Name  string   `json:"name"`
			Tx    string   `json:"tx"`
			Roles []string `json:"roles"`
		} `json:"shared_spends"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.SharedSpends) != 2 {
		t.Fatalf("%d shared spends, want 2", len(f.SharedSpends))
	}
	for _, s := range f.SharedSpends {
		raw, err := hex.DecodeString(s.Tx)
		if err != nil {
			t.Fatal(err)
		}
		tx := NewTransaction()
		if rest, err := tx.ParseFromSlice(raw); err != nil || len(rest) != 0 {
			t.Fatalf("%s: %v, %d bytes left", s.Name, err, len(rest))
		}
		prevouts, _, _, ok := tx.FeeParts()
		if !ok || len(prevouts) != len(s.Roles) {
			t.Fatalf("%s: %d prevouts, want %d", s.Name, len(prevouts), len(s.Roles))
		}
		seen := map[Prevout]bool{}
		for i, p := range prevouts {
			seen[p] = true
			if empty := len(tx.transparentInputs[i].ScriptSig) == 0; empty != (s.Roles[i] == "MEMBER") {
				t.Errorf("%s input %d (%s): empty scriptSig %v", s.Name, i, s.Roles[i], empty)
			}
		}
		if len(seen) != len(s.Roles) {
			t.Errorf("%s: %d distinct coins, want %d", s.Name, len(seen), len(s.Roles))
		}
	}
}
