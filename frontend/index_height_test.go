// Copyright (c) 2026 The Ycash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package frontend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// TestAddressAnswersStateTheirHeight: over a real connection, the address answers carry the tip
// known before the node was asked, as a trailer apart from the headers (a block that arrives while
// the node answers does not count), and a refused question carries none.
func TestAddressAnswersStateTheirHeight(t *testing.T) {
	_, cache := testsetup()
	add := func(h int) {
		if err := cache.Add(h, &walletrpc.CompactBlock{Height: uint64(h), Hash: make([]byte, 32), PrevHash: make([]byte, 32)}); err != nil {
			t.Fatal(err)
		}
	}
	add(380640)
	refuse, next := false, 380641
	previous := common.RawRequest
	common.RawRequest = func(string, []json.RawMessage) (json.RawMessage, error) {
		if refuse {
			return nil, errors.New("-5: Invalid address")
		}
		add(next)
		next++
		return json.RawMessage("[]"), nil
	}
	defer func() { common.RawRequest = previous }()
	s, err := NewLwdStreamer(cache, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	walletrpc.RegisterCompactTxStreamerServer(server, s)
	go func() { _ = server.Serve(l) }()
	defer server.Stop()
	conn, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c := walletrpc.NewCompactTxStreamerClient(conn)
	ctx := context.Background()
	const addr = "s1234567890123456789012345678901234"
	ask := map[string]func(...grpc.CallOption) error{
		"GetTaddressTxids": func(o ...grpc.CallOption) error {
			r, err := c.GetTaddressTxids(ctx, &walletrpc.TransparentAddressBlockFilter{Address: addr, Range: &walletrpc.BlockRange{
				Start: &walletrpc.BlockID{Height: 1}, End: &walletrpc.BlockID{Height: 2000000}}}, o...)
			if err == nil {
				_, err = r.Recv()
			}
			return err
		},
		"GetAddressUtxos": func(o ...grpc.CallOption) error {
			_, err := c.GetAddressUtxos(ctx, &walletrpc.GetAddressUtxosArg{Addresses: []string{addr}}, o...)
			return err
		},
		"GetAddressUtxosStream": func(o ...grpc.CallOption) error {
			r, err := c.GetAddressUtxosStream(ctx, &walletrpc.GetAddressUtxosArg{Addresses: []string{addr}}, o...)
			if err == nil {
				_, err = r.Recv()
			}
			return err
		},
	}
	want := []string{"380640", "380641", "380642"}
	for i, name := range []string{"GetTaddressTxids", "GetAddressUtxos", "GetAddressUtxosStream"} {
		var header, trailer metadata.MD
		if err := ask[name](grpc.Header(&header), grpc.Trailer(&trailer)); err != nil && err != io.EOF {
			t.Fatalf("%s: %v", name, err)
		}
		if v := trailer.Get(heightKey); len(v) != 1 || v[0] != want[i] {
			t.Errorf("%s: trailer %v, want %s", name, v, want[i])
		}
		if len(header.Get("content-type")) == 0 || len(header.Get(heightKey)) != 0 {
			t.Errorf("%s: headers %v", name, header)
		}
	}
	refuse = true
	for name, f := range ask {
		var trailer metadata.MD
		if err := f(grpc.Trailer(&trailer)); err == nil || err == io.EOF || len(trailer.Get(heightKey)) != 0 {
			t.Errorf("%s refused: %v, trailer %v", name, err, trailer)
		}
	}
}
