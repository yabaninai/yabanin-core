package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// sbGapPGStep describes a simple-query round trip without a database process.
type sbGapPGStep struct {
	want []string
	send []pgproto3.BackendMessage
	tx   byte
}

func sbGapPGPool(t *testing.T, steps ...sbGapPGStep) *pgxpool.Pool {
	t.Helper()
	pc, err := pgxpool.ParseConfig("postgres://fixture@127.0.0.1/fixture?sslmode=disable")
	require.NoError(t, err)
	pc.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pc.MaxConns, pc.MinConns = 1, 0
	client, server := net.Pipe()
	t.Cleanup(func() {
		require.NoError(t, client.Close())
		require.NoError(t, server.Close())
	})
	require.NoError(t, server.SetDeadline(time.Now().Add(2*time.Second)))
	dials := make(chan net.Conn, 1)
	dials <- client
	pc.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		select {
		case conn := <-dials:
			return conn, nil
		default:
			return nil, errors.New("unexpected second database connection")
		}
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), pc)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		err := sbGapPGServe(server, steps)
		done <- errors.Join(err, server.Close())
	}()
	t.Cleanup(func() {
		pool.Close()
		require.NoError(t, <-done)
	})
	return pool
}

func sbGapPGServe(conn net.Conn, steps []sbGapPGStep) error {
	if !fuzzSmallResidualsPGStartup(conn) {
		return errors.New("scripted database startup failed")
	}
	backend := pgproto3.NewBackend(conn, conn)
	for _, step := range steps {
		if err := sbGapPGExchange(backend, step); err != nil {
			return err
		}
	}
	msg, err := backend.Receive()
	if err != nil {
		return fmt.Errorf("waiting for database disconnect: %w", err)
	}
	if _, ok := msg.(*pgproto3.Terminate); !ok {
		return fmt.Errorf("unexpected database message after script: %T", msg)
	}
	return nil
}

func sbGapPGExchange(backend *pgproto3.Backend, step sbGapPGStep) error {
	msg, err := backend.Receive()
	if err != nil {
		return fmt.Errorf("waiting for query %q: %w", step.want, err)
	}
	q, ok := msg.(*pgproto3.Query)
	if !ok {
		return fmt.Errorf("waiting for query %q: got %T", step.want, msg)
	}
	sql := strings.Join(strings.Fields(q.String), " ")
	for _, part := range step.want {
		if !strings.Contains(sql, part) {
			return fmt.Errorf("query missing %q: %s", part, q.String)
		}
	}
	for _, reply := range step.send {
		backend.Send(reply)
	}
	status := step.tx
	if status == 0 {
		status = 'I'
	}
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: status})
	return backend.Flush()
}

func sbGapPGRows(want []string, oids []uint32, rows ...[][]byte) sbGapPGStep {
	fields := make([]pgproto3.FieldDescription, len(oids))
	for i, oid := range oids {
		fields[i] = pgproto3.FieldDescription{Name: []byte("fixture"), DataTypeOID: oid, DataTypeSize: -1, TypeModifier: -1}
	}
	step := sbGapPGStep{want: want, send: []pgproto3.BackendMessage{&pgproto3.RowDescription{Fields: fields}}}
	for _, row := range rows {
		step.send = append(step.send, &pgproto3.DataRow{Values: row})
	}
	step.send = append(step.send, &pgproto3.CommandComplete{CommandTag: fmt.Appendf(nil, "SELECT %d", len(rows))})
	return step
}

func sbGapPGCommand(tx byte, tag string, want ...string) sbGapPGStep {
	return sbGapPGStep{want: want, send: []pgproto3.BackendMessage{&pgproto3.CommandComplete{CommandTag: []byte(tag)}}, tx: tx}
}
