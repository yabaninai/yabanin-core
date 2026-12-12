package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func fuzzMxGapCache(f *fuzzSeedRegistrar) {
	mxGapDispatch(f, mxGapCacheMiss, mxGapCacheSet, mxGapLabelCacheError, mxGapLabelCacheRow)
}

type mxGapRedisScript struct {
	commands [][]any
}

func (*mxGapRedisScript) DialHook(next redis.DialHook) redis.DialHook { return next }

func (*mxGapRedisScript) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h *mxGapRedisScript) ProcessHook(_ redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		h.commands = append(h.commands, cmd.Args())
		switch c := cmd.(type) {
		case *redis.StringCmd:
			return redis.Nil
		case *redis.StatusCmd:
			c.SetVal("OK")
			return nil
		default:
			return errors.New("unexpected cache command")
		}
	}
}

func mxGapSetupRedis(t *testing.T) (redisLabelKV, *mxGapRedisScript) {
	t.Helper()
	client := redis.NewClient(&redis.Options{Dialer: seedMcpBackendRejectDial, MaxRetries: -1})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	script := &mxGapRedisScript{}
	client.AddHook(script)
	return redisLabelKV{c: client}, script
}

func mxGapCacheMiss(t *testing.T, _ string) {
	t.Helper()
	kv, script := mxGapSetupRedis(t)
	value, err := kv.Get(t.Context(), "yb:labelpolicy:mx-missing")
	require.ErrorIs(t, err, errLabelMiss)
	require.Empty(t, value)
	require.Equal(t, [][]any{{"get", "yb:labelpolicy:mx-missing"}}, script.commands)
}

func mxGapCacheSet(t *testing.T, text string) {
	t.Helper()
	kv, script := mxGapSetupRedis(t)
	value := `{"required_keys":["` + text + `"]}`
	require.NoError(t, kv.Set(t.Context(), "yb:labelpolicy:mx", value, time.Minute))
	require.Equal(t, [][]any{{"set", "yb:labelpolicy:mx", value, "ex", int64(60)}}, script.commands)
}

func mxGapLabelCacheError(t *testing.T, text string) {
	t.Helper()
	fault := errors.New(text)
	pool := mxGapDBPool(t, fault)
	raw, found, err := (poolLabelDB{pool: pool}).Load(t.Context(), "org-mx")
	require.ErrorIs(t, err, fault)
	require.Nil(t, raw)
	require.False(t, found)
}

func mxGapDBPool(t *testing.T, fault error) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig("host=127.0.0.1 port=5432 user=mx dbname=mx sslmode=disable")
	require.NoError(t, err)
	config.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, fault }
	config.ConnConfig.Fallbacks = nil
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func mxGapPGPool(t *testing.T, policy string) (*pgxpool.Pool, <-chan string) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("host=127.0.0.1 port=5432 user=mx dbname=mx sslmode=disable")
	require.NoError(t, err)
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	client, server := net.Pipe()
	var dialed atomic.Bool
	queries := make(chan string, 1)
	done := make(chan error, 1)
	t.Cleanup(func() {
		clientErr := client.Close()
		err := <-done
		require.NoError(t, clientErr)
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
			require.NoError(t, err)
		}
	})
	go func() {
		serveErr := mxGapPGServe(server, queries, policy)
		done <- errors.Join(serveErr, server.Close())
	}()
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		if dialed.Swap(true) {
			return nil, errors.New("unexpected second label-policy connection")
		}
		return client, nil
	}
	cfg.ConnConfig.Fallbacks = nil
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, queries
}

func mxGapPGServe(conn net.Conn, queries chan<- string, policy string) error {
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return err
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := backend.Flush(); err != nil {
		return err
	}
	msg, err := backend.Receive()
	if err != nil {
		return err
	}
	query, ok := msg.(*pgproto3.Query)
	if !ok {
		return errors.New("expected a simple label-policy query")
	}
	queries <- query.String
	backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("policy"), DataTypeOID: pgtype.JSONBOID, TypeModifier: -1}}})
	backend.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(policy)}})
	backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := backend.Flush(); err != nil {
		return err
	}
	_, err = backend.Receive()
	return err
}

func mxGapLabelCacheRow(t *testing.T, _ string) {
	t.Helper()
	const policy = `{"allowed_keys":["*"],"on_missing":"warn","required_keys":["issue"]}`
	pool, queries := mxGapPGPool(t, policy)
	raw, found, err := (poolLabelDB{pool: pool}).Load(t.Context(), "org-mx")
	require.NoError(t, err)
	require.True(t, found)
	require.JSONEq(t, policy, string(raw))
	require.Equal(t, "SELECT policy FROM label_policies WHERE org_id = 'org-mx'", strings.Join(strings.Fields(<-queries), " "))
}
