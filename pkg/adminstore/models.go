package adminstore

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/reireirei/yabanin/pkg/encryption"
)

// Reason codes for write-side chain rejections: a 400 names the offending
// field instead of letting the write persist configuration the routing map
// can only warn about.
const (
	// ChainReasonInvalidTargets marks chain targets that are unknown or
	// disabled models, empty list members, or tier_pool entries outside the
	// tier vocabulary.
	ChainReasonInvalidTargets = "invalid_chain_targets"
	// ChainReasonCycle marks a chain that repeats a hop (self-reference
	// included): the gateway never tries a repeated hop, so the entry is
	// dead configuration.
	ChainReasonCycle = "chain_cycle"
)

// ChainValidationError is the typed rejection CreateModelWithParams /
// UpdateModelWithParams return for invalid chain fields. Reason is a
// machine-readable code, Field the request field it names and Targets the
// offending entries (empty when the malformation is an empty list member).
type ChainValidationError struct {
	Reason  string
	Field   string
	Targets []string
}

func (e *ChainValidationError) Error() string {
	if len(e.Targets) == 0 {
		return e.Reason + ": " + e.Field
	}
	return e.Reason + ": " + e.Field + ": " + strings.Join(e.Targets, ", ")
}

func chainError(reason, field string, targets []string) *ChainValidationError {
	if targets == nil {
		targets = []string{}
	}
	return &ChainValidationError{Reason: reason, Field: field, Targets: targets}
}

// modelTierVocabulary is the tier_pool vocabulary: the dashboard's
// MODEL_TIERS set. Entries outside it never route (the pool switch buckets
// easy/medium/hard; premium rounds out the routing vocabulary), so they are
// rejected at write time.
var modelTierVocabulary = map[string]bool{"easy": true, "medium": true, "hard": true, "premium": true}

// checkListMembers rejects an empty entry in a written list field. JSON null
// decodes to "" inside a []string, and the router resolves each failover
// entry by name, "" being the default candidate: an empty member is not
// inert. An absent field is not a member, and an empty list stays the way
// to clear the field.
func checkListMembers(field string, members []string) error {
	for _, m := range members {
		if m == "" {
			return chainError(ChainReasonInvalidTargets, field, nil)
		}
	}
	return nil
}

// checkTierPool rejects tier_pool entries outside the tier vocabulary.
func checkTierPool(pool []string) error {
	if err := checkListMembers("tier_pool", pool); err != nil {
		return err
	}
	var bad []string
	for _, t := range pool {
		if !modelTierVocabulary[t] {
			bad = append(bad, t)
		}
	}
	if len(bad) > 0 {
		return chainError(ChainReasonInvalidTargets, "tier_pool", bad)
	}
	return nil
}

// checkStorableTargets rejects a written target name PostgreSQL text cannot
// hold: a NUL byte (what a JSON \u0000 decodes to) or a byte sequence that
// is not UTF-8. The driver would otherwise fail the lock read's parameter
// with an encoding error — not a client rejection; the check therefore runs
// before any SQL.
func checkStorableTargets(fallback *string, failover []string) error {
	if fallback != nil && !storableName(*fallback) {
		return chainError(ChainReasonInvalidTargets, "fallback_model", []string{*fallback})
	}
	for _, f := range failover {
		if !storableName(f) {
			return chainError(ChainReasonInvalidTargets, "failover_models", []string{f})
		}
	}
	return nil
}

// storableName reports whether PostgreSQL text can hold the name. U+FFFD,
// which the JSON decoder writes for undecodable bytes, is valid UTF-8 and
// is left to registry membership.
func storableName(name string) bool {
	return utf8.ValidString(name) && !strings.ContainsRune(name, 0)
}

// chainTargetNames flattens the chain fields into the ordered hop list
// [fallback, failover…], skipping empty entries (legacy rows may hold them).
func chainTargetNames(fallback *string, failover []string) []string {
	var out []string
	if fallback != nil && *fallback != "" {
		out = append(out, *fallback)
	}
	for _, f := range failover {
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// chainCycle is the repeat findChainCycle found: the repeated hop and the
// fields of its first and second occurrence, in chain order.
type chainCycle struct {
	target string
	first  string
	second string
}

// findChainCycle looks for a repeat in a flat chain: [self, fallback_model,
// failover_models…]. The targets' own chains are not expanded, so a ring
// across several models is not a cycle here. The routing map warns the same
// list as chain_cycle; the gateway's attempt chain uses failover_models only
// and skips a name it has already tried.
func findChainCycle(self string, fallback *string, failover []string) (chainCycle, bool) {
	seen := map[string]bool{self: true}
	if fallback != nil && *fallback != "" {
		if seen[*fallback] {
			return chainCycle{target: *fallback, first: "fallback_model", second: "fallback_model"}, true
		}
		seen[*fallback] = true
	}
	for _, t := range failover {
		if t == "" {
			continue
		}
		if seen[t] {
			first := "failover_models"
			if fallbackName(fallback) == t {
				first = "fallback_model"
			}
			return chainCycle{target: t, first: first, second: "failover_models"}, true
		}
		seen[t] = true
	}
	return chainCycle{}, false
}

func fallbackName(fallback *string) string {
	if fallback == nil {
		return ""
	}
	return *fallback
}

// createCycleError labels a create's repeat with its second occurrence.
func createCycleError(c chainCycle) *ChainValidationError {
	return chainError(ChainReasonCycle, c.second, []string{c.target})
}

// updateCycleError labels the repeat an update would store: the second
// occurrence's field when the update writes it, otherwise the first one's.
// A written fallback that repeats a retained failover entry is therefore
// reported against fallback_model, the field the caller can change.
func updateCycleError(c chainCycle, p UpdateModelParams) *ChainValidationError {
	field := c.first
	if (c.second == "fallback_model" && p.FallbackModel != nil) || (c.second == "failover_models" && p.FailoverModels != nil) {
		field = c.second
	}
	return chainError(ChainReasonCycle, field, []string{c.target})
}

// modelQuerier is the read surface a model write's validation and existence
// probe need. Callers pass the transaction the write runs in, so every read
// the decision depends on is bound to the write that follows it.
type modelQuerier interface {
	Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row
}

// chainRow is one models_registry row a chain write depends on.
type chainRow struct {
	enabled  bool
	fallback *string
	failover []string
}

// lockChainRows reads the named registry rows and locks them until the
// transaction ends, so a target cannot be disabled or deleted between the
// validation and the write it guards. Rows lock in model_name order: every
// chain writer then acquires its rows in one global order and two of them
// cannot deadlock. A name without a row is absent from the result.
func lockChainRows(ctx context.Context, q modelQuerier, names []string) (map[string]chainRow, error) {
	rows, err := q.Query(ctx, `SELECT model_name, enabled, fallback_model, failover_models
		FROM models_registry WHERE model_name = ANY($1::text[])
		ORDER BY model_name FOR UPDATE`, names)
	if err != nil {
		return nil, fmt.Errorf("lock registry rows for chain validation: %w", err)
	}
	defer rows.Close()
	locked := make(map[string]chainRow, len(names))
	for rows.Next() {
		var name string
		var r chainRow
		// failover_models is NOT NULL as an array but may hold NULL elements.
		// Only the model's own row needs its stored chain, so a malformed list
		// on any locked row must not fail the read — nor block repairing it.
		var failover []*string
		if err := rows.Scan(&name, &r.enabled, &r.fallback, &failover); err != nil {
			return nil, fmt.Errorf("scan registry row for chain validation: %w", err)
		}
		r.failover = namedHops(failover)
		locked[name] = r
	}
	return locked, rows.Err()
}

// namedHops flattens a stored failover list into its named hops. A NULL
// element is no hop, like the empty name legacy rows may hold.
func namedHops(failover []*string) []string {
	var hops []string
	for _, f := range failover {
		if f != nil {
			hops = append(hops, *f)
		}
	}
	return hops
}

// checkChainField rejects targets of one written chain field that are not
// registered, enabled models.
func checkChainField(field string, targets []string, rows map[string]chainRow) error {
	var bad []string
	for _, t := range targets {
		if r, ok := rows[t]; !ok || !r.enabled {
			bad = append(bad, t)
		}
	}
	if len(bad) > 0 {
		return chainError(ChainReasonInvalidTargets, field, bad)
	}
	return nil
}

// checkWrittenChainTargets validates the WRITTEN targets of both chain
// fields against the locked registry rows, per field so the rejection names
// the offending field.
func checkWrittenChainTargets(fallback *string, failover []string, rows map[string]chainRow) error {
	if fallback != nil && *fallback != "" {
		if err := checkChainField("fallback_model", []string{*fallback}, rows); err != nil {
			return err
		}
	}
	return checkChainField("failover_models", failover, rows)
}

// validateCreateChain gates a create: tier_pool entries must be in the tier
// vocabulary, list members non-empty and storable, chain targets registered
// enabled models, and the chain must not repeat a hop (the new model is its
// head). q is the transaction the INSERT runs in, so the targets stay locked
// from the membership read until the INSERT commits.
func validateCreateChain(ctx context.Context, q modelQuerier, p CreateModelParams) error {
	if err := checkTierPool(p.TierPool); err != nil {
		return err
	}
	if err := checkListMembers("failover_models", p.FailoverModels); err != nil {
		return err
	}
	if err := checkStorableTargets(p.FallbackModel, p.FailoverModels); err != nil {
		return err
	}
	targets := chainTargetNames(p.FallbackModel, p.FailoverModels)
	if len(targets) == 0 {
		return nil
	}
	if c, ok := findChainCycle(p.ModelName, p.FallbackModel, p.FailoverModels); ok {
		return createCycleError(c)
	}
	rows, err := lockChainRows(ctx, q, targets)
	if err != nil {
		return err
	}
	return checkWrittenChainTargets(p.FallbackModel, p.FailoverModels, rows)
}

// mergeWrittenChain overlays written chain fields on stored ones: a nil
// written field keeps the stored value (the partial-update contract).
func mergeWrittenChain(storedFallback *string, storedFailover []string, fallback *string, failover []string) (*string, []string) {
	if fallback == nil {
		fallback = storedFallback
	}
	if failover == nil {
		failover = storedFailover
	}
	return fallback, failover
}

// clearsWholeChain reports whether an update writes both chain fields and
// names no target: the stored chain cannot surface in the result, so there
// is nothing to merge, lock or check.
func clearsWholeChain(p UpdateModelParams) bool {
	if p.FallbackModel == nil || p.FailoverModels == nil {
		return false
	}
	return len(chainTargetNames(p.FallbackModel, p.FailoverModels)) == 0
}

// validateUpdateChain gates the fields an update WRITES: tier_pool entries
// must be in the tier vocabulary, list members non-empty and storable, chain
// targets registered enabled models, and the EFFECTIVE chain (written over
// stored) must not repeat a hop. Retained targets are not re-checked, so
// updates that leave the chain alone keep working against legacy rows.
//
// writable is false when chain fields are written but the model's own row
// was absent from the lock read: the UPDATE would take a newer snapshot and
// could hit a row created since, merged against nothing. The written values
// are still validated; the caller then keeps the update as the no-op it is
// for a missing model.
func validateUpdateChain(ctx context.Context, q modelQuerier, p UpdateModelParams) (writable bool, err error) {
	if err := checkTierPool(p.TierPool); err != nil {
		return false, err
	}
	if err := checkListMembers("failover_models", p.FailoverModels); err != nil {
		return false, err
	}
	if err := checkStorableTargets(p.FallbackModel, p.FailoverModels); err != nil {
		return false, err
	}
	if p.FallbackModel == nil && p.FailoverModels == nil {
		return true, nil
	}
	if clearsWholeChain(p) {
		return true, nil
	}
	return validateMergedChain(ctx, q, p)
}

// validateMergedChain locks the model's own row with the written targets
// inside the UPDATE's transaction and checks the chain the update would
// store. That row lock is what serializes concurrent partial updates: the
// second one validates against the first one's committed chain instead of
// both passing on the pre-update row and together writing a repeat. It
// reports false when the model's own row was absent from the lock read.
func validateMergedChain(ctx context.Context, q modelQuerier, p UpdateModelParams) (bool, error) {
	targets := chainTargetNames(p.FallbackModel, p.FailoverModels)
	rows, err := lockChainRows(ctx, q, append([]string{p.ModelName}, targets...))
	if err != nil {
		return false, err
	}
	stored, found := rows[p.ModelName]
	fallback, failover := mergeWrittenChain(stored.fallback, stored.failover, p.FallbackModel, p.FailoverModels)
	if c, ok := findChainCycle(p.ModelName, fallback, failover); ok {
		return false, updateCycleError(c, p)
	}
	if err := checkWrittenChainTargets(p.FallbackModel, p.FailoverModels, rows); err != nil {
		return false, err
	}
	return found, nil
}

// withModelTx runs fn in one transaction. A rejected fn is rolled back, so
// a validation failure leaves no state change; a committed fn published the
// write together with the state it was validated against.
func (s *Store) withModelTx(ctx context.Context, fn func(tx auditTx) error) error {
	tx, err := s.db.BeginAuditTx(ctx)
	if err != nil {
		return fmt.Errorf("begin model tx: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit model tx: %w", err)
	}
	return nil
}

// prepareUpstreamKey returns the DB value for a provider API key.
//
// encryptor is an error — silent plaintext at rest is rejected. Dev/test
// runs (and an explicit YABANIN_ENCRYPTION_ALLOW_PLAINTEXT=1) keep the
// historical plaintext behavior with a loud warning.
func (s *Store) prepareUpstreamKey(key *string) (*string, error) {
	if key == nil {
		// No key supplied is a legitimate no-op, not a nil error pair:
		// the caller keeps its nil field unchanged.
		return nil, nil //nolint:nilnil // documented no-op contract
	}
	if s.enc == nil {
		if encryption.PlaintextWritesAllowed() {
			if s.log != nil {
				s.log.Warn("provider API key stored as PLAINTEXT: no encryption_key configured (dev/test fallback; production refuses this)")
			}
			return key, nil
		}
		return nil, fmt.Errorf("refusing to store provider API key as plaintext: encryption_key is not configured; set encryption_key (YABANIN_ENCRYPTION_KEY) before writing provider credentials")
	}
	ct, err := s.enc.Encrypt(*key)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt API key: %w", err)
	}
	return &ct, nil
}

// CreateModel creates a new model entry.
//
// Backward-compatible wrapper around CreateModelWithParams for callers that
// only need the legacy (name, display, tier, url, key) tuple.
func (s *Store) CreateModel(ctx context.Context, modelName, displayName, tier string, upstreamURL, upstreamAPIKey *string) (*ModelRegistry, error) {
	return s.CreateModelWithParams(ctx, CreateModelParams{
		ModelName:      modelName,
		DisplayName:    displayName,
		Tier:           tier,
		UpstreamURL:    upstreamURL,
		UpstreamAPIKey: upstreamAPIKey,
	})
}

// CreateModelWithParams creates a model with the full P3.3 parameter set
// (provider, fallback chain, tier pool, per-model timeout). DB-side defaults
// apply when optional fields are nil/empty. The chain fields are validated
// in the same transaction as the INSERT, so an invalid chain is refused
// with a ChainValidationError before any write and a target cannot change
// between the check and the write.
func (s *Store) CreateModelWithParams(ctx context.Context, p CreateModelParams) (*ModelRegistry, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}
	var m *ModelRegistry
	err := s.withModelTx(ctx, func(tx auditTx) error {
		if err := validateCreateChain(ctx, tx, p); err != nil {
			return err
		}
		var err error
		m, err = s.insertModel(ctx, tx, p)
		return err
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

// insertModel writes one validated create inside tx.
func (s *Store) insertModel(ctx context.Context, tx auditTx, p CreateModelParams) (*ModelRegistry, error) {
	encryptedKey, err := s.prepareUpstreamKey(p.UpstreamAPIKey)
	if err != nil {
		return nil, err
	}
	if p.Provider == "" {
		p.Provider = "openai-compat"
	}
	if p.FailoverModels == nil {
		p.FailoverModels = []string{}
	}
	if p.TierPool == nil {
		p.TierPool = []string{}
	}

	var m ModelRegistry
	err = tx.QueryRow(ctx,
		`INSERT INTO models_registry
		     (model_name, display_name, tier, upstream_url, upstream_api_key,
		      provider, fallback_model, failover_models, tier_pool, upstream_timeout_ms)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 RETURNING id::text, model_name, display_name, tier,
		           upstream_url::text, upstream_api_key::text,
		           provider, fallback_model, failover_models, tier_pool, upstream_timeout_ms,
		           enabled, created_at`,
		p.ModelName, p.DisplayName, p.Tier, p.UpstreamURL, encryptedKey,
		p.Provider, p.FallbackModel, p.FailoverModels, p.TierPool, p.UpstreamTimeoutMs,
	).Scan(&m.ID, &m.ModelName, &m.DisplayName, &m.Tier,
		&m.UpstreamURL, &m.UpstreamAPIKey,
		&m.Provider, &m.FallbackModel, &m.FailoverModels, &m.TierPool, &m.UpstreamTimeoutMs,
		&m.Enabled, &m.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("create model: %w", err)
	}
	return &m, nil
}

// scanModel scans a full ModelRegistry row using the P3.3 column set.
//
// Reads never fail on legacy plaintext values (read-only until the one-time
// migration re-encrypts them); enc:-prefixed ciphertext must decrypt or the
// read errors — serving raw ciphertext or an empty key silently would be
// worse than failing.
func (s *Store) scanModel(row scanner) (*ModelRegistry, error) {
	var m ModelRegistry
	err := row.Scan(&m.ID, &m.ModelName, &m.DisplayName, &m.Tier,
		&m.UpstreamURL, &m.UpstreamAPIKey,
		&m.Provider, &m.FallbackModel, &m.FailoverModels, &m.TierPool, &m.UpstreamTimeoutMs,
		&m.Enabled, &m.CreatedAt)
	if err != nil {
		return nil, err
	}
	if s.enc != nil && m.UpstreamAPIKey != nil && encryption.IsEncrypted(*m.UpstreamAPIKey) {
		decrypted, err := s.enc.Decrypt(*m.UpstreamAPIKey)
		if err != nil {
			return nil, fmt.Errorf("failed to decrypt API key: %w", err)
		}
		m.UpstreamAPIKey = stringPtr(string(decrypted))
	} else if m.UpstreamAPIKey != nil && *m.UpstreamAPIKey != "" && s.log != nil {
		// Legacy plaintext row: readable-only. Warn so ops run the migration.
		s.log.Warn("model upstream_api_key is stored as PLAINTEXT (legacy row); run secret migration to encrypt it",
			"model", m.ModelName)
	}
	return &m, nil
}

// modelColumns is the canonical SELECT column list for models_registry.
// The id projection is aliased so that a bare `id` in ORDER BY (the sort key
// and the pagination tie-breaker) binds to the integer column: a bare name
// that matches an output column sorts by that column, and text order of
// integers is not numeric order.
const modelColumns = `id::text AS registry_id, model_name, display_name, tier,
       upstream_url::text, upstream_api_key::text,
       provider, fallback_model, failover_models, tier_pool, upstream_timeout_ms,
       enabled, created_at`

// GetModelByName returns a model by name.
func (s *Store) GetModelByName(ctx context.Context, modelName string) (*ModelRegistry, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}
	row := s.db.QueryRow(ctx,
		`SELECT `+modelColumns+` FROM models_registry WHERE model_name = $1`,
		modelName,
	)
	m, err := s.scanModel(row)
	if err != nil {
		return nil, fmt.Errorf("get model: %w", err)
	}
	return m, nil
}

// ListModels returns a page of models.
func (s *Store) ListModels(ctx context.Context, f PageFilter) ([]*ModelRegistry, int64, error) {
	if s.db == nil {
		return nil, 0, fmt.Errorf("database not available")
	}
	if f.PageSize <= 0 {
		f = NewPageFilter(f.Page, f.PageSize)
	}
	var total int64
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM models_registry`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count models: %w", err)
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+modelColumns+`
		 FROM models_registry`+
			f.OrderBy(ModelSortColumns, "created_at", false)+
			` LIMIT $1 OFFSET $2`,
		f.PageSize, f.Offset(),
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list models: %w", err)
	}
	defer rows.Close()

	var models []*ModelRegistry
	for rows.Next() {
		m, err := s.scanModel(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan model: %w", err)
		}
		models = append(models, m)
	}
	return models, total, rows.Err()
}

// UpdateModelEnabled toggles the enabled status of a model.
func (s *Store) UpdateModelEnabled(ctx context.Context, modelName string, enabled bool) error {
	if s.db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := s.db.Exec(ctx,
		`UPDATE models_registry SET enabled = $1 WHERE model_name = $2`,
		enabled, modelName,
	)
	if err != nil {
		return fmt.Errorf("update model enabled: %w", err)
	}
	return nil
}

// DeleteModel deletes a model by name.
func (s *Store) DeleteModel(ctx context.Context, modelName string) error {
	if s.db == nil {
		return fmt.Errorf("database not available")
	}
	result, err := s.db.Exec(ctx,
		`DELETE FROM models_registry WHERE model_name = $1`,
		modelName,
	)
	if err != nil {
		return fmt.Errorf("delete model: %w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("model not found")
	}
	return nil
}

// --- Routing Rules ---

// UpdateModel updates display_name, tier, upstream_url, upstream_api_key, and/or enabled for a model.
func (s *Store) UpdateModel(ctx context.Context, modelName, displayName string, tier *string, upstreamURL *string, upstreamAPIKey *string, enabled *bool) error {
	if s.db == nil {
		return fmt.Errorf("database not available")
	}
	var set []string
	var args []interface{}
	n := 1
	set = append(set, fmt.Sprintf("display_name = $%d", n))
	args = append(args, displayName)
	n++
	if tier != nil {
		set = append(set, fmt.Sprintf("tier = $%d", n))
		args = append(args, *tier)
		n++
	}
	if upstreamURL != nil {
		set = append(set, fmt.Sprintf("upstream_url = $%d", n))
		args = append(args, *upstreamURL)
		n++
	}
	if upstreamAPIKey != nil {
		keyVal, err := s.prepareUpstreamKey(upstreamAPIKey)
		if err != nil {
			return err
		}
		if keyVal != nil {
			set = append(set, fmt.Sprintf("upstream_api_key = $%d", n))
			args = append(args, *keyVal)
			n++
		}
	}
	if enabled != nil {
		set = append(set, fmt.Sprintf("enabled = $%d", n))
		args = append(args, *enabled)
		n++
	}
	set = append(set, "updated_at = now()")
	args = append(args, modelName)
	query := fmt.Sprintf(`UPDATE models_registry SET %s WHERE model_name = $%d`, joinSetClauses(set), n)
	if _, err := s.db.Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("update model: %w", err)
	}
	return nil
}

// modelIdentityClauses appends the SET clauses and positional args for the
// identity fields of an update: display name, tier and the upstream
// credentials. clear_upstream_key together with upstream_api_key in one
// call is ambiguous — refuse instead of silently picking one.
func (s *Store) modelIdentityClauses(p UpdateModelParams, set *[]string, args *[]interface{}, n *int) error {
	if p.DisplayName != nil {
		*set = append(*set, fmt.Sprintf("display_name = $%d", *n))
		*args = append(*args, *p.DisplayName)
		*n++
	}
	if p.Tier != nil {
		*set = append(*set, fmt.Sprintf("tier = $%d", *n))
		*args = append(*args, *p.Tier)
		*n++
	}
	if p.UpstreamURL != nil {
		*set = append(*set, fmt.Sprintf("upstream_url = $%d", *n))
		*args = append(*args, *p.UpstreamURL)
		*n++
	}
	if p.ClearUpstreamKey {
		if p.UpstreamAPIKey != nil {
			return fmt.Errorf("clear_upstream_key and upstream_api_key are mutually exclusive")
		}
		*set = append(*set, "upstream_api_key = NULL")
	}
	if p.UpstreamAPIKey != nil {
		keyVal, err := s.prepareUpstreamKey(p.UpstreamAPIKey)
		if err != nil {
			return err
		}
		if keyVal != nil {
			*set = append(*set, fmt.Sprintf("upstream_api_key = $%d", *n))
			*args = append(*args, *keyVal)
			*n++
		}
	}
	return nil
}

// modelRoutingClauses appends the SET clauses and positional args for the
// routing fields of an update: provider, the fallback chain, the tier pool,
// the per-model timeout and the enabled flag.
func modelRoutingClauses(p UpdateModelParams, set *[]string, args *[]interface{}, n *int) {
	if p.Provider != nil {
		*set = append(*set, fmt.Sprintf("provider = $%d", *n))
		*args = append(*args, *p.Provider)
		*n++
	}
	if p.FallbackModel != nil {
		*set = append(*set, fmt.Sprintf("fallback_model = $%d", *n))
		*args = append(*args, *p.FallbackModel)
		*n++
	}
	if p.FailoverModels != nil {
		*set = append(*set, fmt.Sprintf("failover_models = $%d", *n))
		*args = append(*args, p.FailoverModels)
		*n++
	}
	if p.TierPool != nil {
		*set = append(*set, fmt.Sprintf("tier_pool = $%d", *n))
		*args = append(*args, p.TierPool)
		*n++
	}
	if p.UpstreamTimeoutMs != nil {
		*set = append(*set, fmt.Sprintf("upstream_timeout_ms = $%d", *n))
		*args = append(*args, *p.UpstreamTimeoutMs)
		*n++
	}
	if p.Enabled != nil {
		*set = append(*set, fmt.Sprintf("enabled = $%d", *n))
		*args = append(*args, *p.Enabled)
		*n++
	}
}

// verifyModelExists reports whether the registry holds a model by name.
func verifyModelExists(ctx context.Context, q modelQuerier, name string) error {
	var exists bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM models_registry WHERE model_name = $1)`, name).Scan(&exists)
	if err != nil {
		return fmt.Errorf("check model existence: %w", err)
	}
	if !exists {
		return fmt.Errorf("model not found: %s", name)
	}
	return nil
}

// UpdateModelWithParams performs a partial update on a model using the full
// P3.3 parameter set. Nil fields are skipped; non-nil fields are applied.
// The written chain fields are validated in the same transaction as the
// UPDATE (see validateUpdateChain), so an invalid chain is refused with a
// ChainValidationError before any write; retained fields of a legacy row
// are not re-checked. A model absent from the lock read is not written (see
// validateMergedChain), but its identity fields are still validated: the
// credential refusal never depended on the row existing.
func (s *Store) UpdateModelWithParams(ctx context.Context, p UpdateModelParams) error {
	if s.db == nil {
		return fmt.Errorf("database not available")
	}
	return s.withModelTx(ctx, func(tx auditTx) error {
		writable, err := validateUpdateChain(ctx, tx, p)
		if err != nil {
			return err
		}
		set, args, err := s.modelUpdateClauses(p)
		if err != nil {
			return err
		}
		if !writable {
			return nil
		}
		return s.execModelUpdate(ctx, tx, p, set, args)
	})
}

// modelUpdateClauses builds the SET clause and positional arguments of an
// update. Building the clause validates the identity fields and prepares
// the key, which preceded every UPDATE before chain validation existed and
// must therefore not depend on the row being there.
func (s *Store) modelUpdateClauses(p UpdateModelParams) ([]string, []interface{}, error) {
	var set []string
	var args []interface{}
	n := 1
	if err := s.modelIdentityClauses(p, &set, &args, &n); err != nil {
		return nil, nil, err
	}
	modelRoutingClauses(p, &set, &args, &n)
	return set, args, nil
}

// execModelUpdate runs one validated partial update inside tx.
func (s *Store) execModelUpdate(ctx context.Context, tx auditTx, p UpdateModelParams, set []string, args []interface{}) error {
	if len(set) == 0 {
		return verifyModelExists(ctx, tx, p.ModelName)
	}
	set = append(set, "updated_at = now()")
	args = append(args, p.ModelName)
	// Every parameterized clause binds exactly one argument, so the model
	// name is the first position after them.
	query := fmt.Sprintf(`UPDATE models_registry SET %s WHERE model_name = $%d`, joinSetClauses(set), len(args))
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("update model: %w", err)
	}
	return nil
}

// BumpModelVersion bumps the version column on a models_registry entry,
// which triggers the DB trigger to cascade model_version updates into
// cache_entries (invalidating stale cached responses).
func (s *Store) BumpModelVersion(ctx context.Context, modelName string) error {
	if s.db == nil {
		return fmt.Errorf("database not available")
	}
	res, err := s.db.Exec(ctx,
		`UPDATE models_registry SET version = version + 1 WHERE model_name = $1`,
		modelName,
	)
	if err != nil {
		return fmt.Errorf("bump model version: %w", err)
	}
	if res.RowsAffected() == 0 {
		return fmt.Errorf("model not found: %s", modelName)
	}
	return nil
}

// MigratePlaintextSecrets re-encrypts legacy plaintext upstream_api_key rows
// encryption key). Idempotent: enc:-prefixed rows are skipped, and each row
// is updated only while its stored value still matches what was read.
// Without an encryptor it is a no-op (0, nil) — plaintext stays read-only.
// Returns the number of rows migrated.
func (s *Store) MigratePlaintextSecrets(ctx context.Context) (int, error) {
	if s.db == nil {
		return 0, fmt.Errorf("database not available")
	}
	if s.enc == nil {
		return 0, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT id::text, upstream_api_key::text FROM models_registry
		 WHERE upstream_api_key IS NOT NULL AND upstream_api_key <> ''
		   AND upstream_api_key NOT LIKE 'enc:%'`)
	if err != nil {
		return 0, fmt.Errorf("scan plaintext api keys: %w", err)
	}
	defer rows.Close()

	migrated := 0
	for rows.Next() {
		var id, plain string
		if err := rows.Scan(&id, &plain); err != nil {
			return migrated, fmt.Errorf("scan plaintext api key row: %w", err)
		}
		ct, err := s.enc.Encrypt(plain)
		if err != nil {
			return migrated, fmt.Errorf("encrypt api key for model %s: %w", id, err)
		}
		tag, err := s.db.Exec(ctx,
			`UPDATE models_registry SET upstream_api_key = $1
			 WHERE id::text = $2 AND upstream_api_key = $3`,
			ct, id, plain)
		if err != nil {
			return migrated, fmt.Errorf("migrate api key for model %s: %w", id, err)
		}
		if tag.RowsAffected() > 0 {
			migrated++
			if s.log != nil {
				s.log.Info("migrated plaintext upstream_api_key to encrypted storage", "model_id", id)
			}
		}
	}
	return migrated, rows.Err()
}
