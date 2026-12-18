package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/config"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/router"
	"github.com/stretchr/testify/require"
)

// One simple-protocol connection per net.Pipe; no database or listener is involved.
// Unexpected SQL fails rather than returning plausible, unverified fixture data.
type gwGapReply struct {
	columns []uint32
	rows    [][]string
	tag     string
}

func gwGapSQLPool(t *testing.T, answer func(string) gwGapReply) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://fixture@127.0.0.1/fixture?sslmode=disable")
	require.NoError(t, err)
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	var workers sync.WaitGroup
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		workers.Go(func() { gwGapSQLServe(server, answer) })
		return client, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		pool.Close()
		workers.Wait()
	})
	return pool
}

func gwGapSQLServe(conn net.Conn, answer func(string) gwGapReply) {
	defer func() { _ = conn.Close() }()
	if !fuzzSmallResidualsPGStartup(conn) {
		return
	}
	backend := pgproto3.NewBackend(conn, conn)
	for {
		message, err := backend.Receive()
		if err != nil {
			return
		}
		query, ok := message.(*pgproto3.Query)
		if !ok {
			return
		}
		gwGapSQLSend(backend, answer(strings.Join(strings.Fields(query.String), " ")))
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if err := backend.Flush(); err != nil {
			return
		}
	}
}

func gwGapSQLSend(backend *pgproto3.Backend, reply gwGapReply) {
	if reply.tag == "" {
		backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "XX000", Message: "fixture refused SQL"})
		return
	}
	if len(reply.columns) != 0 {
		var fields []pgproto3.FieldDescription
		for _, oid := range reply.columns {
			fields = append(fields, pgproto3.FieldDescription{Name: []byte("value"), DataTypeOID: oid, DataTypeSize: -1})
		}
		backend.Send(&pgproto3.RowDescription{Fields: fields})
	}
	for _, row := range reply.rows {
		values := make([][]byte, len(row))
		for i, v := range row {
			if v != "<NULL>" {
				values[i] = []byte(v)
			}
		}
		backend.Send(&pgproto3.DataRow{Values: values})
	}
	backend.Send(&pgproto3.CommandComplete{CommandTag: []byte(reply.tag)})
}

func fuzzGwGapStore(f *fuzzSeedRegistrar) {
	gwGapDispatch(f, gwGapLineageAppend(true), gwGapLineageAppend(false), gwGapMigrateKeys,
		gwGapCanarySnapshot, gwGapAgentName, gwGapPinnedShadow, gwGapDurableGuard)
}

func gwGapLineageAppend(accept bool) func(*testing.T, string) {
	return func(t *testing.T, text string) {
		t.Helper()
		priv, pub := signingKeyFixture(t)
		writes := make(chan string, 1)
		pool := gwGapSQLPool(t, func(sql string) gwGapReply {
			switch {
			case strings.Contains(sql, "FROM org_lineage_keys"):
				return gwGapReply{[]uint32{25, 17, 25}, [][]string{{"key-1", `\x` + hex.EncodeToString(pub), base64.StdEncoding.EncodeToString(priv)}}, "SELECT 1"}
			case strings.HasPrefix(sql, "INSERT INTO lineage_outbox"):
				writes <- sql
				if accept {
					return gwGapReply{tag: "INSERT 0 1"}
				}
			}
			return gwGapReply{}
		})
		logs := &captureLog{}
		w := &gatewayWiring{pool: pool, l: slog.New(logs)}
		var gw gateway
		gw.cfg.Region = "sg"
		wireLineage(t.Context(), w, &gw)
		t.Cleanup(func() { gw.lineageAsync.Close(time.Second) })
		var ev eventpub.Event
		gw.attachLineage(t.Context(), "org", text, "winner", resolver.ModelInfo{Region: "de", Provider: "operator"}, nil, &ev, w.l)
		select {
		case sql := <-writes:
			require.Contains(t, sql, text)
			require.Contains(t, sql, "key-1")
		default:
			t.Fatalf("missing outbox insert: %s", logs.String())
		}
		if !accept {
			require.Empty(t, ev.InferenceRegion)
			require.Contains(t, logs.String(), "failed to append lineage ledger")
			return
		}
		require.Equal(t, "DE", ev.InferenceRegion)
		require.Equal(t, "endpoint_pinned", ev.RegionEvidence)
		require.Equal(t, "sg", ev.LogStorageRegion)
		require.Equal(t, "operator", ev.ProviderEntityJurisdiction)
		require.Contains(t, logs.String(), "lineage attestation committed")
	}
}

func gwGapMigrateKeys(t *testing.T, text string) {
	t.Helper()
	priv := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	legacy := base64.StdEncoding.EncodeToString(priv)
	pool := gwGapSQLPool(t, func(sql string) gwGapReply {
		switch {
		case strings.Contains(sql, "FROM models_registry"):
			return gwGapReply{[]uint32{25, 25}, [][]string{{"model-1", text}}, "SELECT 1"}
		case strings.Contains(sql, "FROM org_lineage_keys"):
			return gwGapReply{[]uint32{25, 25}, [][]string{{"key-1", legacy}}, "SELECT 1"}
		case strings.Contains(sql, "'enc:") && strings.Contains(sql, "WHERE"):
			return gwGapReply{tag: "UPDATE 1"}
		default:
			return gwGapReply{}
		}
	})
	var cfg config.Gateway
	sum := sha256.Sum256([]byte("gateway fixture"))
	cfg.EncryptionKey = hex.EncodeToString(sum[:])
	logs := &captureLog{}
	w, err := newGatewayWiring(cfg, nil, pool, slog.New(logs), t.Context(), PolicyWiring{}, JWTWiring{}, CircuitScopeWiring{})
	require.NoError(t, err)
	var gw gateway
	wireLineage(t.Context(), w, &gw)
	t.Cleanup(func() { gw.lineageAsync.Close(time.Second) })
	require.Contains(t, logs.String(), "migrated plaintext upstream_api_key rows to encrypted storage | count=1")
	require.Contains(t, logs.String(), "migrated plaintext lineage private keys to encrypted storage | count=1")
}

const gwGapTimestamp = "2026-01-01 01:02:03+00"

func gwGapCanarySnapshot(t *testing.T, text string) {
	t.Helper()
	const tenant = "00000000-0000-4000-8000-000000000001"
	pool := gwGapSQLPool(t, func(sql string) gwGapReply {
		switch {
		case strings.Contains(sql, "FROM canary_rollout_versions"):
			return gwGapReply{[]uint32{25, 25, 25, 23, 25, 25, 23, 25, 25, 1184}, [][]string{{"v1", "r1", tenant, "1", "base", "candidate", "25", "active", "owner", gwGapTimestamp}}, "SELECT 1"}
		case strings.Contains(sql, "FROM canary_rollouts"):
			return gwGapReply{[]uint32{25, 25, 25, 16, 23, 1184, 1184}, [][]string{
				{"r1", tenant, text, "t", "1", gwGapTimestamp, gwGapTimestamp},
				{"r2", tenant, "disabled", "f", "0", gwGapTimestamp, gwGapTimestamp}}, "SELECT 2"}
		case sql == "begin", sql == "commit", strings.HasPrefix(sql, "SET TRANSACTION"), strings.Contains(sql, "set_config"):
			return gwGapReply{tag: "OK"}
		default:
			return gwGapReply{}
		}
	})
	s := adminstore.New(pool, testLogger(), nil)
	rows, err := canarySnapshotLoader(s).LoadCanaryRollouts(t.Context(), tenant)
	require.NoError(t, err)
	require.Equal(t, []router.CanaryRollout{{RolloutID: "r1", Name: text, Version: 1, BaseModel: "base", CanaryModel: "candidate", Percent: 25}}, rows)
}

func gwGapAgentName(t *testing.T, text string) {
	t.Helper()
	pool := gwGapSQLPool(t, func(sql string) gwGapReply {
		if !strings.Contains(sql, "FROM agent_keys WHERE id =") {
			return gwGapReply{}
		}
		return gwGapReply{[]uint32{25, 25, 25, 25, 16, 1184, 1184, 25, 1184, 20},
			[][]string{{"agent", "hashed", "tenant", text, "t", gwGapTimestamp, "<NULL>", "<NULL>", "<NULL>", "<NULL>"}}, "SELECT 1"}
	})
	w := &gatewayWiring{pool: pool, l: testLogger(), adminStore: adminstore.New(pool, testLogger(), nil)}
	w.cfg.MCPGatewayEnabled = true
	var gw gateway
	require.NoError(t, buildGatewayEgress(t.Context(), w, &gw))
	require.Equal(t, text, gw.mcpAgentName(t.Context(), "agent"))
}

func gwGapPinnedShadow(t *testing.T, text string) {
	t.Helper()
	pool := gwGapSQLPool(t, func(sql string) gwGapReply {
		if strings.Contains(sql, "SELECT residency_region FROM organizations") {
			return gwGapReply{[]uint32{pgtype.TextOID}, [][]string{{"sg"}}, "SELECT 1"}
		}
		return gwGapReply{}
	})
	w := &gatewayWiring{pool: pool, l: testLogger(), adminStore: adminstore.New(pool, testLogger(), nil)}
	w.cfg.Shadow.Enabled, w.cfg.Shadow.SampleRate, w.cfg.Shadow.Model = true, 1, text
	var gw gateway
	gwGapRestoreShadow(t)
	configureShadowDispatcher(w, &gw)
	mirror, why := gw.shadow.ShouldMirror(t.Context(), "primary", "org")
	require.False(t, mirror)
	require.Contains(t, why, "residency")
}

func gwGapDurableGuard(t *testing.T, text string) {
	t.Helper()
	pool := gwGapSQLPool(t, func(sql string) gwGapReply {
		if strings.Contains(sql, "FROM guard_pack_state") {
			return gwGapReply{
				[]uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.Int8OID, pgtype.TextOID, pgtype.TextOID},
				[][]string{{"golden@1", "core", "owner", gwGapTimestamp, "0", "", ""}},
				"SELECT 1",
			}
		}
		return gwGapReply{}
	})
	signedWiringEnv(t, "testdata/guardpack", "")
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "golden")
	w := &gatewayWiring{pool: pool, l: testLogger()}
	w.cfg.GuardMode = "deny"
	var gw gateway
	gw.log = w.l
	require.NoError(t, loadGuardHooks(t.Context(), w, &gw))
	require.NotNil(t, gw.guardWatch)
	_, err := gw.applyEgressGuards([]byte("GOLDEN_BLOCK_VALUE " + text))
	require.ErrorIs(t, err, guardhooks.ErrDenied)
}
