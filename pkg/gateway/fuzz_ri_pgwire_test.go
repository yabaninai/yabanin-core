package cli

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// Each exchange pins both the query that is allowed and the database outcome.
// A script exhausted too early or left partly unused fails the posture.
type riGapPGExchange struct {
	query    string
	contains []string
	reply    []pgproto3.BackendMessage
	status   byte
}

type riGapPGScript struct {
	mu      sync.Mutex
	steps   []riGapPGExchange
	problem string
	workers sync.WaitGroup
}

func riGapPGPool(t *testing.T, steps []riGapPGExchange) *pgxpool.Pool {
	t.Helper()
	s := &riGapPGScript{steps: steps}
	cfg, err := pgxpool.ParseConfig("postgres://ri@127.0.0.1/ri?sslmode=disable")
	require.NoError(t, err)
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		s.workers.Go(func() { s.riGapPGServe(server) })
		return client, nil
	}
	cfg.MinConns, cfg.MaxConns = 0, 1
	p, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		p.Close()
		s.workers.Wait()
		require.Empty(t, s.problem)
		require.Empty(t, s.steps, "expected additional SQL")
	})
	return p
}

func (s *riGapPGScript) riGapPGServe(conn net.Conn) {
	defer func() {
		if err := conn.Close(); err != nil {
			s.mu.Lock()
			s.problem = fmt.Sprintf("close script connection: %v", err)
			s.mu.Unlock()
		}
	}()
	if !fuzzSmallResidualsPGStartup(conn) {
		return
	}
	b := pgproto3.NewBackend(conn, conn)
	for {
		msg, err := b.Receive()
		if err != nil {
			return
		}
		q, ok := msg.(*pgproto3.Query)
		if !ok {
			return // Terminate, or a protocol the script did not expect.
		}
		step := s.riGapPGNext(q.String)
		for _, reply := range step.reply {
			b.Send(reply)
		}
		b.Send(&pgproto3.ReadyForQuery{TxStatus: step.status})
		if err := b.Flush(); err != nil {
			return
		}
	}
}

func (s *riGapPGScript) riGapPGNext(sql string) riGapPGExchange {
	s.mu.Lock()
	defer s.mu.Unlock()
	query := strings.Join(strings.Fields(sql), " ")
	if len(s.steps) == 0 {
		s.problem = "unexpected SQL: " + query
		return riGapPGError("", 'I', "unexpected query")
	}
	step := s.steps[0]
	s.steps = s.steps[1:]
	if !strings.HasPrefix(query, step.query) {
		s.problem = fmt.Sprintf("query %q does not begin with %q", query, step.query)
	}
	for _, needle := range step.contains {
		if !strings.Contains(query, needle) {
			s.problem = fmt.Sprintf("query %q does not contain %q", query, needle)
		}
	}
	return step
}

func riGapPGCommand(query, tag string, status byte, contains ...string) riGapPGExchange {
	return riGapPGExchange{query: query, contains: contains, status: status,
		reply: []pgproto3.BackendMessage{&pgproto3.CommandComplete{CommandTag: []byte(tag)}}}
}

func riGapPGError(query string, status byte, message string) riGapPGExchange {
	return riGapPGExchange{query: query, status: status, reply: []pgproto3.BackendMessage{
		&pgproto3.ErrorResponse{Severity: "ERROR", Code: "40003", Message: message},
	}}
}

// A nil row is an empty result with the correct schema, not a NULL column.
func riGapPGRows(query string, status byte, columns []uint32, row []string, contains ...string) riGapPGExchange {
	desc := &pgproto3.RowDescription{}
	for _, oid := range columns {
		desc.Fields = append(desc.Fields, pgproto3.FieldDescription{Name: []byte("value"), DataTypeOID: oid})
	}
	reply := []pgproto3.BackendMessage{desc}
	tag := "SELECT 0"
	if row != nil {
		data := &pgproto3.DataRow{}
		for _, value := range row {
			data.Values = append(data.Values, []byte(value))
		}
		reply = append(reply, data)
		tag = "SELECT 1"
	}
	reply = append(reply, &pgproto3.CommandComplete{CommandTag: []byte(tag)})
	return riGapPGExchange{query: query, contains: contains, status: status, reply: reply}
}
