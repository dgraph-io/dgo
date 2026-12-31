/*
 * SPDX-FileCopyrightText: © 2017-2025 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package dgo

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/dgraph-io/dgo/v250/protos/api"
)

// abortingAlpha is a gRPC server that accepts a mutation and aborts its commit, on both commit
// paths, the way a Dgraph server does. It runs in this process, so the tests need no cluster.
type abortingAlpha struct {
	api.UnimplementedDgraphServer

	abort error // what every commit is aborted with
}

func (a *abortingAlpha) Query(_ context.Context, req *api.Request) (*api.Response, error) {
	if req.CommitNow {
		return nil, a.abort
	}
	return &api.Response{Txn: &api.TxnContext{StartTs: 1}}, nil
}

func (a *abortingAlpha) CommitOrAbort(_ context.Context, tc *api.TxnContext) (
	*api.TxnContext, error) {

	if tc.Aborted {
		// A discard. The server accepts it.
		return tc, nil
	}
	return nil, a.abort
}

// dialAbortingAlpha starts an abortingAlpha on an in-memory connection and returns a client that
// talks to it over real gRPC.
func dialAbortingAlpha(t *testing.T, abort error) *Dgraph {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	api.RegisterDgraphServer(server, &abortingAlpha{abort: abort})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient("passthrough:///abortingAlpha",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return NewDgraphClient(api.NewDgraphClient(conn))
}

// TestTxnAbortOverTheWire sends an abort across a real gRPC connection and checks the reason the
// transaction reports. TestTxnAbort hands the transaction an error value directly. This test
// proves the part that one assumes: that the ErrorInfo detail a server attaches to an abort
// survives the trip, in the trailers of the call, and reaches Txn.AbortReason.
func TestTxnAbortOverTheWire(t *testing.T) {
	const legacy = "Transaction has been aborted. Please retry"
	ctx := context.Background()

	// What a later server might send: the detail, and a message without the category prefix. A
	// reason that comes back can therefore only have been read from the detail.
	withoutPrefix := legacy + ". Reworded by a later server"
	detailed, err := status.New(codes.Aborted, withoutPrefix).WithDetails(
		&errdetails.ErrorInfo{Reason: "stale-startts", Domain: abortErrorInfoDomain})
	require.NoError(t, err)

	t.Run("Commit reads the reason from the detail", func(t *testing.T) {
		txn := dialAbortingAlpha(t, detailed.Err()).NewTxn()
		_, err := txn.Mutate(ctx, setName)
		require.NoError(t, err)

		requireErrAborted(t, txn.Commit(ctx))
		require.Equal(t, AbortReasonStaleStartTs, txn.AbortReason())
		require.Equal(t, withoutPrefix, txn.AbortMessage())
	})

	t.Run("Mutate with CommitNow reads the reason from the detail", func(t *testing.T) {
		txn := dialAbortingAlpha(t, detailed.Err()).NewTxn()
		_, err := txn.Mutate(ctx, &api.Mutation{SetNquads: setName.SetNquads, CommitNow: true})

		requireErrAborted(t, err)
		require.Equal(t, AbortReasonStaleStartTs, txn.AbortReason())
		require.Equal(t, withoutPrefix, txn.AbortMessage())
	})

	// What a server from before the detail sends: the category prefix, and no detail.
	t.Run("a server without the detail falls back to the prefix", func(t *testing.T) {
		withPrefix := "conflict: " + legacy + ". Another transaction committed to one of the same keys"
		txn := dialAbortingAlpha(t, status.Error(codes.Aborted, withPrefix)).NewTxn()
		_, err := txn.Mutate(ctx, setName)
		require.NoError(t, err)

		requireErrAborted(t, txn.Commit(ctx))
		require.Equal(t, AbortReasonConflict, txn.AbortReason())
		require.Equal(t, withPrefix, txn.AbortMessage())
	})
}
