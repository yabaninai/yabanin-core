package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/stretchr/testify/require"
)

func adGapOrgSettingsFailure(t *testing.T, text string) {
	t.Helper()
	cfg := adGapOrgSettingsPool(t)
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("unexpected dial on closed pool")
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	pool.Close()
	settings, err := reservationOrgLoader(pool)(t.Context(), text)
	require.ErrorContains(t, err, "closed pool")
	require.Equal(t, budget.OrgSettings{Mode: budget.ModeOff}, settings)
}

func adGapOrgSettingsLoad(t *testing.T, text string) {
	t.Helper()
	cfg := adGapOrgSettingsPool(t)
	client, server := net.Pipe()
	dials := make(chan net.Conn, 1)
	dials <- client
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		select {
		case conn := <-dials:
			return conn, nil
		default:
			return nil, errors.New("fixture permits only one connection")
		}
	}
	done := make(chan error, 1)
	requests := make(chan string, 1)
	t.Cleanup(func() {
		clientErr := client.Close()
		serverErr := server.Close()
		fixtureErr := <-done
		require.NoError(t, clientErr)
		require.NoError(t, serverErr)
		require.NoError(t, fixtureErr)
	})
	go func() {
		done <- adGapSettingsServe(server, requests)
	}()
	require.NoError(t, client.SetDeadline(time.Now().Add(time.Second)))
	require.NoError(t, server.SetDeadline(time.Now().Add(time.Second)))
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	digest := sha256.Sum256([]byte(text))
	digest[6] = digest[6]&0x0f | 0x40
	digest[8] = digest[8]&0x3f | 0x80
	org := fmt.Sprintf("%x-%x-%x-%x-%x", digest[:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16])
	settings, err := reservationOrgLoader(pool)(t.Context(), org)
	require.NoError(t, err)
	require.Equal(t, budget.OrgSettings{Mode: budget.ModeShadow, DefaultOutCapTokens: 640}, settings)
	query := <-requests
	require.Contains(t, query, "default_output_cap_tokens")
	require.Contains(t, strings.Join(strings.Fields(query), " "), "WHERE id = '"+org+"'")
}

func adGapOrgSettingsPool(t *testing.T) *pgxpool.Config {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgresql://fixture@127.0.0.1:1/fixture?sslmode=disable")
	require.NoError(t, err)
	cfg.ConnConfig.Fallbacks = nil
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.MinConns = 0
	cfg.MinIdleConns = 0
	cfg.MaxConns = 1
	return cfg
}

// The concrete pgx pool reads one scripted row over an in-process pipe.
func adGapSettingsServe(conn net.Conn, requests chan<- string) error {
	if !fuzzSmallResidualsPGStartup(conn) {
		return errors.New("settings fixture: startup handshake failed")
	}
	backend := pgproto3.NewBackend(conn, conn)
	msg, err := backend.Receive()
	if err != nil {
		return err
	}
	query, ok := msg.(*pgproto3.Query)
	if !ok || !strings.Contains(query.String, "FROM organizations") {
		return fmt.Errorf("settings fixture: expected organization query, got %T", msg)
	}
	requests <- query.String
	backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
		{Name: []byte("mode"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1},
		{Name: []byte("default_output_cap_tokens"), DataTypeOID: 20, DataTypeSize: 8, TypeModifier: -1},
	}})
	backend.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("shadow"), []byte("640")}})
	backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := backend.Flush(); err != nil {
		return err
	}
	// pgx writes Terminate on Close; consuming it lets pool cleanup finish.
	msg, err = backend.Receive()
	if err != nil {
		return err
	}
	if _, ok := msg.(*pgproto3.Terminate); !ok {
		return fmt.Errorf("settings fixture: expected termination, got %T", msg)
	}
	return nil
}
