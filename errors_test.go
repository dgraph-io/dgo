/*
 * SPDX-FileCopyrightText: © 2017-2025 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package dgo_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgo/v250"
	"github.com/dgraph-io/dgo/v250/protos/api"
)

func TestTxnErrFinished(t *testing.T) {
	dg, cancel := getDgraphClient()
	defer cancel()

	ctx := context.Background()
	err := dg.Alter(ctx, &api.Operation{DropAll: true})
	require.NoError(t, err)

	op := &api.Operation{}
	op.Schema = `email: string @index(exact) .`
	err = dg.Alter(ctx, op)
	require.NoError(t, err)

	mu := &api.Mutation{
		SetNquads: []byte(`_:user1 <email> "user1@company1.io" .`),
		CommitNow: true,
	}
	txn := dg.NewTxn()
	_, err = txn.Mutate(context.Background(), mu)
	require.NoError(t, err, "first mutation should be successful")

	// Run the mutation again on same transaction.
	_, err = txn.Mutate(context.Background(), mu)
	require.Equal(t, err, dgo.ErrFinished, "should have returned ErrFinished")
}

func TestTxnErrReadOnly(t *testing.T) {
	dg, cancel := getDgraphClient()
	defer cancel()

	ctx := context.Background()
	err := dg.Alter(ctx, &api.Operation{DropAll: true})
	require.NoError(t, err)

	op := &api.Operation{}
	op.Schema = `email: string @index(exact) .`
	err = dg.Alter(ctx, op)
	require.NoError(t, err)

	mu := &api.Mutation{SetNquads: []byte(`_:user1 <email> "user1@company1.io" .`)}

	// Run mutation on ReadOnly transaction.
	_, err = dg.NewReadOnlyTxn().Mutate(context.Background(), mu)
	require.Equal(t, err, dgo.ErrReadOnly)
}

func TestTxnErrAborted(t *testing.T) {
	dg, cancel := getDgraphClient()
	defer cancel()

	ctx := context.Background()
	err := dg.Alter(ctx, &api.Operation{DropAll: true})
	require.NoError(t, err)

	op := &api.Operation{}
	op.Schema = `email: string @index(exact) .`
	err = dg.Alter(ctx, op)
	require.NoError(t, err)

	mu1 := &api.Mutation{
		SetNquads: []byte(`_:user1 <email> "user1@company1.io" .`),
		CommitNow: true,
	}

	// Insert first record.
	_, err = dg.NewTxn().Mutate(context.Background(), mu1)
	require.NoError(t, err, "first mutation failed")

	q := `{
		v as var(func: eq(email, "user1@company1.io"))
	}
	`
	mu2 := &api.Mutation{
		SetNquads: []byte(`uid(v) <email> "updated1@company1.io" .`),
	}

	// Run same mutation using two transactions.
	txn1 := dg.NewTxn()
	txn2 := dg.NewTxn()

	req := &api.Request{Query: q, Mutations: []*api.Mutation{mu2}}
	ctx1, ctx2 := context.Background(), context.Background()
	_, err = txn1.Do(ctx1, req)
	require.NoError(t, err)
	_, err = txn2.Do(ctx2, req)
	require.NoError(t, err)

	err = txn1.Commit(ctx1)
	require.NoError(t, err)
	err = txn2.Commit(ctx2)
	requireConflictAbort(t, txn2, err)
	requireNoAbortReported(t, txn1)
}

// TestTxnErrAbortedCommitNow aborts a transaction inside Mutate with CommitNow rather than in
// Commit: the transaction reads, another one commits a write to the same edge, and then the
// first one writes it.
func TestTxnErrAbortedCommitNow(t *testing.T) {
	dg, cancel := getDgraphClient()
	defer cancel()

	ctx := context.Background()
	require.NoError(t, dg.Alter(ctx, &api.Operation{DropAll: true}))
	require.NoError(t, dg.Alter(ctx, &api.Operation{Schema: `email: string @index(exact) .`}))

	resp, err := dg.NewTxn().Mutate(ctx, &api.Mutation{
		SetNquads: []byte(`_:user1 <email> "user1@company1.io" .`),
		CommitNow: true,
	})
	require.NoError(t, err, "first mutation failed")
	uid := resp.Uids["user1"]
	require.NotEmpty(t, uid)

	// The query gives the transaction its start timestamp.
	loser := dg.NewTxn()
	_, err = loser.Query(ctx, `{ q(func: eq(email, "user1@company1.io")) { uid } }`)
	require.NoError(t, err)

	winner := dg.NewTxn()
	_, err = winner.Mutate(ctx, &api.Mutation{
		SetNquads: []byte(`<` + uid + `> <email> "winner@company1.io" .`),
		CommitNow: true,
	})
	require.NoError(t, err)
	requireNoAbortReported(t, winner)

	_, err = loser.Mutate(ctx, &api.Mutation{
		SetNquads: []byte(`<` + uid + `> <email> "loser@company1.io" .`),
		CommitNow: true,
	})
	requireConflictAbort(t, loser, err)

	// The winner's write is the one that stands.
	resp, err = dg.NewReadOnlyTxn().Query(ctx, `{ q(func: uid(`+uid+`)) { email } }`)
	require.NoError(t, err)
	require.JSONEq(t, `{"q":[{"email":"winner@company1.io"}]}`, string(resp.Json))
}

// requireConflictAbort checks what a transaction reports once it has lost a write-write conflict:
// err is dgo.ErrAborted itself, so that callers comparing with == match, and the transaction
// gives the reason.
func requireConflictAbort(t *testing.T, txn *dgo.Txn, err error) {
	t.Helper()
	require.True(t, err == dgo.ErrAborted, "want dgo.ErrAborted itself, got %T: %v", err, err)

	legacy := dgo.ErrAborted.Error()
	msg := txn.AbortMessage()
	t.Logf("abort reason %q: %s", txn.AbortReason(), msg)

	if msg == legacy {
		// A server that predates abort reasons sends the bare sentence, and no category.
		require.Equal(t, dgo.AbortReasonUnknown, txn.AbortReason())
		return
	}
	require.True(t, strings.HasPrefix(msg, "conflict: "+legacy),
		"a conflict abort names its category, then keeps the legacy sentence: %q", msg)
	require.Equal(t, dgo.AbortReasonConflict, txn.AbortReason())
}

// requireNoAbortReported checks a transaction the server did not abort.
func requireNoAbortReported(t *testing.T, txn *dgo.Txn) {
	t.Helper()
	require.Equal(t, dgo.AbortReasonUnknown, txn.AbortReason())
	require.Empty(t, txn.AbortMessage())
}
