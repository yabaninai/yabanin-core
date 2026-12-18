package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func residencyStartupOrg(t *testing.T, db *pgxpool.Pool, store *adminstore.Store, region string) string {
	t.Helper()
	org, err := store.CreateOrganization(t.Context(), "Residency fixture", "residency-"+uuid.NewString())
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, err := db.Exec(ctx, "DELETE FROM org_credits WHERE org_id = $1", org.ID)
		assert.NoError(t, err)
		assert.NoError(t, store.DeleteOrganization(ctx, org.ID))
	})
	require.NoError(t, store.UpdateOrgResidencyRegion(t.Context(), org.ID, region))
	return org.ID
}

func residencyStartupPins(sg, in []byte) string {
	return fmt.Sprintf("sg_pdpa_mas=%x,in_dpdp_rbi=%x", sha256.Sum256(sg), sha256.Sum256(in))
}

func residencyStartupEnforcer(t *testing.T, boot func() (*gateway, error)) residencyChecker {
	t.Helper()
	gw, err := boot()
	require.NoError(t, err)
	require.NotNil(t, gw)
	require.NotNil(t, gw.residencyEnforcer)
	return gw.residencyEnforcer
}

func requireResidencyStartupFailure(t *testing.T, boot func() (*gateway, error), pack, cause string) {
	t.Helper()
	gw, err := boot()
	require.ErrorContains(t, err, pack)
	require.ErrorContains(t, err, cause)
	require.Nil(t, gw, "a partially configured gateway escaped startup")
}

func requireResidencyStartupDenial(t *testing.T, decision policy.Decision, violation string) {
	t.Helper()
	require.False(t, decision.Allowed)
	require.NotEmpty(t, decision.Reason)
	require.Empty(t, decision.RemappedModel)
	require.Equal(t, []string{violation}, decision.Violations)
}

func TestResidencyPinnedGatewayStartup(t *testing.T) {
	for _, key := range []string{"YABANIN_ML_PACK_DIR", "YABANIN_EMBEDDER_ENABLED", "YABANIN_EMBEDDER_MODEL", "YABANIN_CLASSIFIER_SERVICE_URL", "YABANIN_KMS_KEYSET_FILE"} {
		t.Setenv(key, "")
	}
	db := testdb.Postgres(t)
	log := slog.New(slog.DiscardHandler)
	store := adminstore.New(db, log, nil)
	sgOrg := residencyStartupOrg(t, db, store, "SG")
	inOrg := residencyStartupOrg(t, db, store, "IN")
	idOrg := residencyStartupOrg(t, db, store, "ID")
	jpOrg := residencyStartupOrg(t, db, store, "JP")
	// Only the gateway uses this pool. Fixture cleanup retains an independent connection.
	pool := testdb.PostgresPool(t, func(pc *pgxpool.Config) { pc.MaxConns = 8 })
	rdb := testdb.Redis(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	boot := func() (*gateway, error) {
		cfg := packCompositionConfig(false)
		cfg.EventStream = "residency-" + uuid.NewString()
		return buildGateway(cfg, rdb, pool, log, ctx, JWTWiring{}, CircuitScopeWiring{})
	}
	check := func(enforcer residencyChecker, org string, dest policy.Region) policy.Decision {
		return enforcer.Enforce(t.Context(), org, "example-model", dest, "openai")
	}

	sg, err := os.ReadFile("../../packs/residency/sg_pdpa_mas.json")
	require.NoError(t, err)
	in, err := os.ReadFile("../../packs/residency/in_dpdp_rbi.json")
	require.NoError(t, err)
	dir := t.TempDir()
	sgPath, inPath := filepath.Join(dir, "sg_pdpa_mas.json"), filepath.Join(dir, "in_dpdp_rbi.json")
	require.NoError(t, os.WriteFile(sgPath, sg, 0o600))
	require.NoError(t, os.WriteFile(inPath, in, 0o600))
	stageResidencyPackAssets(t)
	t.Setenv("YABANIN_RESIDENCY_PACK_DIR", dir)
	t.Setenv("YABANIN_RESIDENCY_PACK_PINS", residencyStartupPins(sg, in))
	first := residencyStartupEnforcer(t, boot)
	sgAllow := policy.Decision{Allowed: true, Region: "SG", PackID: "sg_pdpa_mas"}
	inAllow := policy.Decision{Allowed: true, Region: "IN", PackID: "in_dpdp_rbi"}
	idAllow := policy.Decision{Allowed: true, Region: "ID", PackID: "id_pdp"}
	jpAllow := policy.Decision{Allowed: true, Region: "JP", PackID: "jp_appi"}
	require.Equal(t, sgAllow, check(first, sgOrg, "EU"))
	require.Equal(t, inAllow, check(first, inOrg, "SG"))
	require.Equal(t, idAllow, check(first, idOrg, "SG"))
	require.Equal(t, jpAllow, check(first, jpOrg, "JP"))
	requireResidencyStartupDenial(t, check(first, inOrg, "CN"), "blacklist:CN")

	nextSG := bytes.Replace(sg, []byte(`"EU"`), []byte(`"US"`), 1)
	nextIN := bytes.Replace(in, []byte(`"SG"`), []byte(`"EU"`), 1)
	require.NotEqual(t, sg, nextSG)
	require.NotEqual(t, in, nextIN)
	require.NoError(t, os.WriteFile(sgPath, nextSG, 0o600))
	requireResidencyStartupFailure(t, boot, "sg_pdpa_mas", "digest mismatch")
	t.Setenv("YABANIN_RESIDENCY_PACK_PINS", residencyStartupPins(nextSG, in))
	require.NoError(t, os.WriteFile(inPath, nextIN, 0o600))
	requireResidencyStartupFailure(t, boot, "in_dpdp_rbi", "digest mismatch")
	require.Equal(t, sgAllow, check(first, sgOrg, "EU"))
	require.Equal(t, inAllow, check(first, inOrg, "SG"))

	idPin := pinResidencyUS(t, dir, residencyTestID, `"allowed_jurisdictions": ["ID", "SG"]`)
	jpPin := pinResidencyUS(t, dir, residencyTestJP, `"allowed_jurisdictions": ["JP"]`)
	allPins := residencyStartupPins(nextSG, nextIN) + "," + idPin + "," + jpPin
	t.Setenv("YABANIN_RESIDENCY_PACK_PINS", allPins)
	second := residencyStartupEnforcer(t, boot)
	require.Equal(t, idAllow, check(second, idOrg, "US"))
	require.Equal(t, jpAllow, check(second, jpOrg, "US"))
	requireResidencyStartupDenial(t, check(second, idOrg, "SG"), "jurisdiction:SG")
	requireResidencyStartupDenial(t, check(second, jpOrg, "JP"), "jurisdiction:JP")
	requireResidencyStartupDenial(t, check(first, idOrg, "US"), "jurisdiction:US")
	requireResidencyStartupDenial(t, check(first, jpOrg, "US"), "jurisdiction:US")
	require.Equal(t, sgAllow, check(second, sgOrg, "US"))
	require.Equal(t, inAllow, check(second, inOrg, "EU"))
	requireResidencyStartupDenial(t, check(second, sgOrg, "EU"), "jurisdiction:EU")
	requireResidencyStartupDenial(t, check(second, inOrg, "SG"), "jurisdiction:SG")
	require.Equal(t, sgAllow, check(first, sgOrg, "EU"))
	require.Equal(t, inAllow, check(first, inOrg, "SG"))

	require.NoError(t, store.UpdateOrgResidencyRegion(t.Context(), sgOrg, "IN"))
	require.Equal(t, inAllow, check(second, sgOrg, "EU"))
	require.NoError(t, store.UpdateOrgResidencyRegion(t.Context(), sgOrg, "SG"))
	require.Equal(t, sgAllow, check(second, sgOrg, "US"))

	invalid := []byte(`{"schema_version":"policy.membership.v1"}`)
	require.NoError(t, os.WriteFile(inPath, invalid, 0o600))
	t.Setenv("YABANIN_RESIDENCY_PACK_PINS", residencyStartupPins(nextSG, invalid))
	requireResidencyStartupFailure(t, boot, "in_dpdp_rbi", "membership:")
	require.NoError(t, os.Remove(inPath))
	t.Setenv("YABANIN_RESIDENCY_PACK_PINS", residencyStartupPins(nextSG, nextIN))
	requireResidencyStartupFailure(t, boot, "in_dpdp_rbi", "regular file")
	require.Equal(t, sgAllow, check(second, sgOrg, "US"))
	require.Equal(t, inAllow, check(second, inOrg, "EU"))

	t.Setenv("YABANIN_RESIDENCY_PACK_DIR", "")
	t.Setenv("YABANIN_RESIDENCY_PACK_PINS", "")
	t.Setenv("YABANIN_RESIDENCY_ASSETS", dir)
	requireResidencyStartupFailure(t, boot, "sg_pdpa_mas", "digest mismatch")
	require.NoError(t, os.WriteFile(sgPath, sg, 0o600))
	requireResidencyStartupFailure(t, boot, "in_dpdp_rbi", "regular file")
	require.NoError(t, os.WriteFile(inPath, in, 0o600))
	for _, id := range []string{residencyTestID, residencyTestJP} {
		requireResidencyStartupFailure(t, boot, id, "digest mismatch")
		require.NoError(t, os.Remove(filepath.Join(dir, id+".json")))
		requireResidencyStartupFailure(t, boot, id, "regular file")
		writeResidencyPackFixture(t, dir, id, readResidencyPackFixture(t, id))
	}
	defaults := residencyStartupEnforcer(t, boot)
	require.Equal(t, idAllow, check(defaults, idOrg, "ID"))
	require.Equal(t, jpAllow, check(defaults, jpOrg, "JP"))
	requireResidencyStartupDenial(t, check(defaults, idOrg, "JP"), "jurisdiction:JP")
	requireResidencyStartupDenial(t, check(defaults, jpOrg, "ID"), "jurisdiction:ID")
	require.Equal(t, sgAllow, check(defaults, sgOrg, "EU"))
	require.Equal(t, inAllow, check(defaults, inOrg, "SG"))
	requireResidencyStartupDenial(t, check(defaults, sgOrg, "US"), "jurisdiction:US")
	require.Equal(t, inAllow, check(second, inOrg, "EU"))

	pool.Close()
	require.Error(t, pool.Ping(t.Context()))
	denied := check(second, inOrg, "EU")
	require.False(t, denied.Allowed)
	require.NotEmpty(t, denied.Reason)
	require.Empty(t, denied.RemappedModel)
	require.Equal(t, denied, check(defaults, inOrg, "SG"))
}
