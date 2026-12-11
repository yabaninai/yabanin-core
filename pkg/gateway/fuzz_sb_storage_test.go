package cli

import (
	"encoding/hex"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/reireirei/yabanin/pkg/batchstore"
	"github.com/stretchr/testify/require"
)

func fuzzSbGapStorage(f *fuzzSeedRegistrar) {
	sbGapDispatch(f, sbGapFileUpload, sbGapFileReadDelete, sbGapSpoolCap, sbGapBatchMalformed, sbGapBatchLineCap,
		sbGapBatchUnsupported, sbGapBatchCreate, sbGapBatchList, sbGapBatchMissing,
		sbGapBatchPending, sbGapBatchResult, sbGapBatchResultMissing, sbGapBatchResultUnavailable, sbGapBatchCancel)
}

func sbGapFileSpool(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := filesSpoolDir
	filesSpoolDir = dir
	t.Cleanup(func() { filesSpoolDir = old })
	return dir
}

func sbGapSpoolCap(t *testing.T, _ string) {
	t.Helper()
	dir := sbGapFileSpool(t)
	const header = "--fixture\r\nContent-Disposition: form-data; name=\"file\"; filename=\"large.bin\"\r\n\r\n"
	body := io.MultiReader(strings.NewReader(header), io.LimitReader(sbGapLongBody{}, batchstore.MaxFileSizeBytes+1), strings.NewReader("\r\n--fixture--\r\n"))
	part, err := multipart.NewReader(body, "fixture").NextPart()
	require.NoError(t, err)
	spool, err := spoolFilePart(part)
	if spool != nil {
		defer spool.discard()
	}
	require.ErrorIs(t, err, errFilePartTooLarge)
	require.Nil(t, spool)
	require.Empty(t, spoolDirList(t, dir))
}

const (
	sbGapOrg        = "org-a"
	sbGapFile       = "file-seed"
	sbGapOutputFile = "file-output"
	sbGapBatch      = "batch-seed"
	sbGapStamp      = "2026-09-06 12:00:00+00"
	sbGapExpiry     = "2026-10-06 12:00:00+00"
	sbGapBatchPath  = "/v1/batches/" + sbGapBatch
)

func sbGapStoreRouter(t *testing.T, steps ...sbGapPGStep) *chi.Mux {
	t.Helper()
	gw := filesBatchGateway(t, "http://unused.invalid", sbGapPGPool(t, steps...))
	gw.batchStore.SetClock(fixedBudgetNow)
	return batchTestRouter(gw)
}

func sbGapFileRows(want []string, id, purpose, content string, includeContent bool) sbGapPGStep {
	oids := []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int8OID, pgtype.TimestamptzOID, pgtype.TimestamptzOID}
	row := [][]byte{[]byte(id), []byte(sbGapOrg), []byte("seed.jsonl"), []byte(purpose), fmt.Appendf(nil, "%d", len(content)), []byte(sbGapStamp), []byte(sbGapExpiry)}
	if includeContent {
		oids = append(oids, pgtype.ByteaOID)
		row = append(row, []byte(`\x`+hex.EncodeToString([]byte(content))))
	}
	return sbGapPGRows(want, oids, row)
}

func sbGapFileUpload(t *testing.T, text string) {
	t.Helper()
	dir := sbGapFileSpool(t)
	insert := sbGapPGRows([]string{"INSERT INTO batch_files", "'org-a'", "'seed.jsonl'", "'batch'", hex.EncodeToString([]byte(text))},
		[]uint32{pgtype.TimestamptzOID, pgtype.TimestamptzOID}, [][]byte{[]byte(sbGapStamp), []byte(sbGapExpiry)})
	router := sbGapStoreRouter(t, insert)
	rec := uploadFile(t, router, sbGapOrg, "seed.jsonl", "batch", []byte(text))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	id := fileID(t, rec)
	require.Regexp(t, `^file-[0-9a-f]{24}$`, id)
	require.JSONEq(t, sbGapFileObjectJSON(id, text), rec.Body.String())
	require.Empty(t, spoolDirList(t, dir))
}

func sbGapFileObjectJSON(id, content string) string {
	return fmt.Sprintf(`{"id":%q,"object":"file","bytes":%d,"filename":"seed.jsonl","purpose":"batch","status":"uploaded","created_at":1788696000,"expires_at":1791288000}`, id, len(content))
}

func sbGapFileReadDelete(t *testing.T, content string) {
	t.Helper()
	const path = "/v1/files/" + sbGapFile
	router := sbGapStoreRouter(t,
		sbGapFileRows([]string{"FROM batch_files WHERE org_id = 'org-a'", "LIMIT '100'"}, sbGapFile, "batch", content, false),
		sbGapFileRows([]string{"FROM batch_files WHERE id = 'file-seed' AND org_id = 'org-a'"}, sbGapFile, "batch", content, false),
		sbGapFileRows([]string{"expires_at, content FROM batch_files", "id = 'file-seed' AND org_id = 'org-a'"}, sbGapFile, "batch", content, true),
		sbGapPGCommand('I', "DELETE 1", "DELETE FROM batch_files WHERE id = 'file-seed' AND org_id = 'org-a'"),
		sbGapPGCommand('I', "DELETE 0", "DELETE FROM batch_files WHERE id = 'file-seed' AND org_id = 'org-a'"),
	)
	want := sbGapFileObjectJSON(sbGapFile, content)
	rec := callJSON(t, router, http.MethodGet, "/v1/files", sbGapOrg, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"object":"list","data":[`+want+`]}`, rec.Body.String())
	rec = callJSON(t, router, http.MethodGet, path, sbGapOrg, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, want, rec.Body.String())
	rec = callJSON(t, router, http.MethodGet, path+"/content", sbGapOrg, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
	require.Equal(t, content, rec.Body.String())
	rec = callJSON(t, router, http.MethodDelete, path, sbGapOrg, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"id":"file-seed","object":"file","deleted":true}`, rec.Body.String())
	rec = callJSON(t, router, http.MethodDelete, path, sbGapOrg, "")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Equal(t, "file not found", paidUnaryEnvelope(t, rec).Message)
}

func sbGapBatchMalformed(t *testing.T, _ string) {
	t.Helper()
	sbGapBatchSubmitError(t, "{not json}\n", "", "invalid_batch_file", "line 1: invalid JSON")
}

func sbGapBatchLineCap(t *testing.T, text string) {
	t.Helper()
	lines := make([]string, batchstore.MaxBatchLines+1)
	for i := range lines {
		lines[i] = lineFor(fmt.Sprintf("item-%d", i), "m", text)
	}
	sbGapBatchSubmitError(t, strings.Join(lines, "\n"), "", "too_many_requests_in_batch", "batch exceeds the maximum of 1000 requests")
}

func sbGapBatchUnsupported(t *testing.T, text string) {
	t.Helper()
	sbGapBatchSubmitError(t, lineFor("item", "m", text), `,"endpoint":"/v1/embeddings"`, "unsupported_endpoint", "only /v1/chat/completions batches are supported")
}

func sbGapBatchSubmitError(t *testing.T, content, requestFields, code, message string) {
	t.Helper()
	router := sbGapStoreRouter(t, sbGapFileRows([]string{"expires_at, content FROM batch_files", "'file-seed'", "'org-a'"}, sbGapFile, "batch", content, true))
	rec := callJSON(t, router, http.MethodPost, "/v1/batches", sbGapOrg, `{"input_file_id":"file-seed"`+requestFields+`}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, code, paidUnaryEnvelope(t, rec).Code)
	require.Equal(t, message, paidUnaryEnvelope(t, rec).Message)
}

func sbGapBatchCreate(t *testing.T, text string) {
	t.Helper()
	purpose := sbGapPGRows([]string{"SELECT purpose FROM batch_files", "'file-seed'", "'org-a'", "FOR UPDATE"}, []uint32{pgtype.TextOID}, [][]byte{[]byte("batch")})
	purpose.tx = 'T'
	job := sbGapPGRows([]string{"INSERT INTO batch_jobs", "'org-a'", "'key-1'", "'file-seed'", "'/v1/chat/completions'", "'validating'"},
		[]uint32{pgtype.TimestamptzOID, pgtype.TimestamptzOID, pgtype.TimestamptzOID}, [][]byte{[]byte(sbGapStamp), []byte(sbGapStamp), []byte(sbGapExpiry)})
	job.tx = 'T'
	router := sbGapStoreRouter(t,
		sbGapFileRows([]string{"expires_at, content FROM batch_files", "'file-seed'", "'org-a'"}, sbGapFile, "batch", lineFor("item", "m", text), true),
		sbGapPGCommand('T', "BEGIN", "begin"), purpose, job,
		sbGapPGCommand('T', "INSERT 0 1", "INSERT INTO batch_lines", "'item'", "-l000001", `"content":"`+text+`"`, "'pending'"),
		sbGapPGCommand('I', "COMMIT", "commit"),
	)
	rec := callJSON(t, router, http.MethodPost, "/v1/batches", sbGapOrg, `{"input_file_id":"file-seed"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	id := fileID(t, rec)
	require.Regexp(t, `^batch-[0-9a-f]{24}$`, id)
	require.JSONEq(t, sbGapBatchObjectJSON(id, "validating", "", 0), rec.Body.String())
}

func sbGapBatchRows(want []string, rows ...[][]byte) sbGapPGStep {
	return sbGapPGRows(want, []uint32{
		pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
		pgtype.JSONBOID, pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID, pgtype.Int4OID, pgtype.Int4OID,
		pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.TimestamptzOID, pgtype.TimestamptzOID, pgtype.TimestamptzOID,
	}, rows...)
}

func sbGapBatchRow(id, status, output string, finished bool) [][]byte {
	row := [][]byte{[]byte(id), []byte(sbGapOrg), []byte("key-1"), []byte(sbGapFile), []byte("/v1/chat/completions"),
		nil, []byte(status), []byte("0"), []byte("1"), []byte("0"), []byte("0"),
		nil, nil, nil, []byte(sbGapStamp), []byte(sbGapStamp), nil, []byte(sbGapExpiry)}
	if output != "" {
		row[11] = []byte(output)
		row[9] = []byte("1")
	}
	if finished {
		row[16] = []byte(sbGapStamp)
	}
	return row
}

func sbGapBatchObjectJSON(id, status, extra string, completed int) string {
	return fmt.Sprintf(`{"id":%q,"object":"batch","endpoint":"/v1/chat/completions","status":%q,"request_counts":{"total":1,"completed":%d,"failed":0},"input_file_id":"file-seed","created_at":1788696000,"expires_at":1791288000%s}`,
		id, status, completed, extra)
}

func sbGapBatchLookup() []string {
	return []string{"FROM batch_jobs WHERE id = 'batch-seed' AND org_id = 'org-a'"}
}

func sbGapBatchList(t *testing.T, _ string) {
	t.Helper()
	completed := sbGapBatchRow(sbGapBatch, "completed", sbGapOutputFile, true)
	validating := sbGapBatchRow("batch-next", "validating", "", false)
	router := sbGapStoreRouter(t, sbGapBatchRows([]string{"FROM batch_jobs WHERE org_id = 'org-a'", "LIMIT '100'"}, completed, validating))
	rec := callJSON(t, router, http.MethodGet, "/v1/batches", sbGapOrg, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	first := sbGapBatchObjectJSON(sbGapBatch, "completed", `,"output_file_id":"file-output","completed_at":1788696000`, 1)
	second := sbGapBatchObjectJSON("batch-next", "validating", "", 0)
	require.JSONEq(t, `{"object":"list","data":[`+first+`,`+second+`]}`, rec.Body.String())
}

func sbGapBatchMissing(t *testing.T, _ string) {
	t.Helper()
	want := []string{"FROM batch_jobs WHERE id = 'batch-seed' AND org_id = 'org-other'"}
	router := sbGapStoreRouter(t, sbGapBatchRows(want), sbGapBatchRows(want))
	for _, path := range []string{sbGapBatchPath, sbGapBatchPath + "/results"} {
		rec := callJSON(t, router, http.MethodGet, path, "org-other", "")
		require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		require.Equal(t, "batch not found", paidUnaryEnvelope(t, rec).Message)
	}
}

func sbGapBatchPending(t *testing.T, _ string) {
	t.Helper()
	row := sbGapBatchRows(sbGapBatchLookup(), sbGapBatchRow(sbGapBatch, "validating", "", false))
	router := sbGapStoreRouter(t, row, row)
	rec := callJSON(t, router, http.MethodGet, sbGapBatchPath, sbGapOrg, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, sbGapBatchObjectJSON(sbGapBatch, "validating", "", 0), rec.Body.String())
	rec = callJSON(t, router, http.MethodGet, sbGapBatchPath+"/results", sbGapOrg, "")
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Equal(t, "results_not_ready", paidUnaryEnvelope(t, rec).Code)
}

func sbGapBatchResult(t *testing.T, text string) {
	t.Helper()
	content := `{"custom_id":"item","output":"` + text + `"}` + "\n"
	file := sbGapFileRows([]string{"expires_at, content FROM batch_files", "id = 'file-output' AND org_id = 'org-a'"}, sbGapOutputFile, "batch.output", content, true)
	rec := sbGapBatchReadResult(t, file)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
	require.Equal(t, content, rec.Body.String())
}

func sbGapBatchResultMissing(t *testing.T, _ string) {
	t.Helper()
	file := sbGapPGRows([]string{"expires_at, content FROM batch_files", "id = 'file-output' AND org_id = 'org-a'"}, []uint32{pgtype.TextOID})
	rec := sbGapBatchReadResult(t, file)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Equal(t, "results file not found", paidUnaryEnvelope(t, rec).Message)
}

func sbGapBatchResultUnavailable(t *testing.T, _ string) {
	t.Helper()
	file := sbGapPGStep{
		want: []string{"expires_at, content FROM batch_files", "id = 'file-output' AND org_id = 'org-a'"},
		send: []pgproto3.BackendMessage{&pgproto3.ErrorResponse{Severity: "ERROR", Code: "XX000", Message: "fixture read failure"}},
	}
	rec := sbGapBatchReadResult(t, file)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Equal(t, "batch store unavailable", paidUnaryEnvelope(t, rec).Message)
}

func sbGapBatchReadResult(t *testing.T, file sbGapPGStep) *httptest.ResponseRecorder {
	t.Helper()
	job := sbGapBatchRows(sbGapBatchLookup(), sbGapBatchRow(sbGapBatch, "completed", sbGapOutputFile, true))
	return callJSON(t, sbGapStoreRouter(t, job, file), http.MethodGet, sbGapBatchPath+"/results", sbGapOrg, "")
}

func sbGapBatchCancel(t *testing.T, _ string) {
	t.Helper()
	begin := sbGapPGCommand('T', "BEGIN", "begin")
	commit := sbGapPGCommand('I', "COMMIT", "commit")
	lock := []string{"SELECT status FROM batch_jobs", "id = 'batch-seed' AND org_id = 'org-a'", "FOR UPDATE"}
	validating := sbGapPGRows(lock, []uint32{pgtype.TextOID}, [][]byte{[]byte("validating")})
	cancelled := sbGapPGRows(lock, []uint32{pgtype.TextOID}, [][]byte{[]byte("cancelled")})
	validating.tx, cancelled.tx = 'T', 'T'
	row := sbGapBatchRows(sbGapBatchLookup(), sbGapBatchRow(sbGapBatch, "cancelled", "", true))
	router := sbGapStoreRouter(t, begin, validating,
		sbGapPGCommand('T', "UPDATE 1", "UPDATE batch_jobs SET status = 'cancelled'", "WHERE id = 'batch-seed'"), commit, row,
		begin, cancelled, commit, row)
	for range 2 {
		rec := callJSON(t, router, http.MethodPost, sbGapBatchPath+"/cancel", sbGapOrg, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.JSONEq(t, sbGapBatchObjectJSON(sbGapBatch, "cancelled", `,"completed_at":1788696000`, 0), rec.Body.String())
	}
}
