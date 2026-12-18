package cli

// Each process owns its hook chain. The durable guard_pack_state row
// arbitrates activation and rollback by compare-and-swap. A losing gateway
// adopts the winner when loadable. Admin startup only hydrates the durable
// state.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
)

// coreDurableVersion is the version identity of the built-in hook chain: the
// lifecycle's starting point and the durable record of a rolled-back pack.
const coreDurableVersion = guardhooks.BuiltinChainVersion

// GuardPackPolicyStore is the durable coordination surface both processes
// drive: the policy-version CAS plus the state read used to rebase a
// lifecycle onto the durable record. *policystore.GuardPolicyCAS is the
// production implementation; tests use scripted equivalents.
type GuardPackPolicyStore interface {
	CompareAndSwap(ctx context.Context, from, to string) error
	ActiveGuardPackState(ctx context.Context) (policystore.GuardPackState, error)
}

// compile pin: the durable adapter is the production coordination surface.
var _ GuardPackPolicyStore = (*policystore.GuardPolicyCAS)(nil)

// localGuardPolicyStore is the no-DB fallback: without a database there is
// nothing to coordinate with, so the CAS is a no-op and the state read
// always reports "no durable activation" — the lifecycle keeps the legacy
// env-based bootstrap semantics bit-for-bit.
type localGuardPolicyStore struct{}

func (localGuardPolicyStore) CompareAndSwap(context.Context, string, string) error { return nil }

func (localGuardPolicyStore) ActiveGuardPackState(context.Context) (policystore.GuardPackState, error) {
	return policystore.GuardPackState{}, nil
}

// guardPackPolicyFor selects the coordination point: the durable
// guard_pack_state CAS when a DB pool exists, the local no-op store
// otherwise (no-DB deployments keep working exactly as before — no
// coordination to fail).
func guardPackPolicyFor(pool *pgxpool.Pool) GuardPackPolicyStore {
	if pool == nil {
		return localGuardPolicyStore{}
	}
	return policystore.NewGuardPolicyCAS(pool)
}

// GuardPackDurable is the reconciled guard-pack wiring for one process.
type GuardPackDurable struct {
	// Lifecycle reflects the durable record (nil only together with a
	// non-nil error). When the durable active packs are not loadable on this
	// surface, the lifecycle is rebased onto the durable truth while its
	// hook chain stays the built-in one.
	Lifecycle *guardhooks.PackLifecycle
	// Policy is the durable CAS backing the lifecycle (always non-nil when
	// the lifecycle was built against a DB pool).
	Policy *policystore.GuardPolicyCAS
}

func checkGuardPackRoot(ctx context.Context, policy GuardPackPolicyStore, mode guardhooks.Mode) error {
	if mode == guardhooks.ModeOff {
		return nil
	}
	state, err := policy.ActiveGuardPackState(ctx)
	if err != nil {
		return fmt.Errorf("startup refused (guard packs): read stored selection: %w", err)
	}
	if state.Selection().Version != coreDurableVersion {
		return errors.New("startup refused: YABANIN_GUARD_PACK_DIR is required for the stored guard pack")
	}
	return nil
}

// ReconcileGuardPackLifecycle restores the stored selection by default.
// Environment mode reapplies the supplied sources through the policy store.
// A durable bootstrap requires the same directories and manifest bytes under packRoot.
func ReconcileGuardPackLifecycle(ctx context.Context, pool *pgxpool.Pool, l *slog.Logger, mode guardhooks.Mode, packRoot string, sources []guardhooks.PackSource, verifier guardhooks.SignatureVerifier) (*guardhooks.PackLifecycle, error) {
	source, err := (config.Gateway{}).GuardPackStartup()
	if err != nil {
		return nil, err
	}
	return reconcileGuardPackLifecycle(ctx, guardPackPolicyFor(pool), l, mode, packRoot, sources, verifier, source)
}

// adoptStagedWithPrior re-anchors the idempotent adopt to the durable record.
// In that branch the staged version equals the durable one and an unusable
// previous pack degrades to an unrestorable adopt, so adoptWithPrior cannot
// refuse there on its own; the indirection lets a seed prove a refused adopt
// still refuses startup.
var adoptStagedWithPrior = adoptWithPrior

func reconcileGuardPackLifecycle(ctx context.Context, policy GuardPackPolicyStore, l *slog.Logger, mode guardhooks.Mode, packRoot string, sources []guardhooks.PackSource, verifier guardhooks.SignatureVerifier, source config.GuardPackStartupMode) (*guardhooks.PackLifecycle, error) {
	startup := guardPackStartup{policy: policy, log: l, mode: mode, builtinMode: mode, root: packRoot, verifier: verifier, source: source}
	return startup.start(ctx, func() ([]guardhooks.PackSource, error) {
		return startup.suppliedSources(sources)
	})
}

type guardPackStartup struct {
	source      config.GuardPackStartupMode
	policy      GuardPackPolicyStore
	log         *slog.Logger
	mode        guardhooks.Mode
	builtinMode guardhooks.Mode
	root        string
	verifier    guardhooks.SignatureVerifier
}

func (s guardPackStartup) start(ctx context.Context, bootstrap func() ([]guardhooks.PackSource, error)) (*guardhooks.PackLifecycle, error) {
	state, err := s.policy.ActiveGuardPackState(ctx)
	if err != nil {
		return nil, fmt.Errorf("read durable guard pack state: %w", err)
	}
	if s.source != config.GuardPackStartupEnv && state.ActiveVersion != "" {
		return s.resume(ctx, state)
	}
	sources, err := bootstrap()
	if errors.Is(err, errGuardPackRootUnavailable) && state.ActiveVersion == "" {
		return s.confirmBootstrap(ctx, nil, state.Selection())
	}
	if err != nil {
		return nil, err
	}
	return s.activateBootstrap(ctx, state, sources)
}

// Activate saves the current hook as its rollback target. A version alone
// cannot restore the detectors that were enforcing it.
func (s guardPackStartup) bootstrapLifecycle(state policystore.GuardPackState) *guardhooks.PackLifecycle {
	if state.ActiveManifestSHA256 != "" {
		current, err := s.loadSelection(state)
		if err == nil {
			return current
		}
		s.log.Warn("stored guard pack unavailable for local rollback", "active_version", state.ActiveVersion)
	}
	return guardhooks.NewPackLifecycleAtRevision(state.Selection(), s.mode, s.policy, s.verifier)
}

func (s guardPackStartup) activateBootstrap(ctx context.Context, state policystore.GuardPackState, sources []guardhooks.PackSource) (*guardhooks.PackLifecycle, error) {
	current := state.Selection().Version
	lifecycle := s.bootstrapLifecycle(state)
	if _, err := lifecycle.StageSources(sources); err != nil {
		return nil, err
	}
	if staged := lifecycle.StagedVersion(); staged == current {
		// The legacy store rejects a CAS from a version to itself.
		if err := adoptStagedWithPrior(lifecycle, s.log, s.mode, s.root, state, s.verifier); err != nil {
			return nil, err
		}
		s.log.Info("guard detector packs adopted from the durable policy state", "active_version", current, "mode", s.mode)
		return s.confirmBootstrap(ctx, lifecycle, state.Selection())
	}
	staged := lifecycle.StagedVersion()
	if err := lifecycle.Activate(ctx); err == nil {
		selected := guardhooks.PackRevision{
			Version: staged, Revision: state.Revision + 1, ManifestSHA256: lifecycle.ActiveHook().ManifestSHA256(),
		}
		s.log.Info("guard detector packs activated", "active_version", staged, "mode", s.mode)
		return s.confirmBootstrap(ctx, lifecycle, selected)
	} else if !errors.Is(err, policystore.ErrGuardPackConflict) {
		return nil, err
	}
	state, err := s.policy.ActiveGuardPackState(ctx)
	if err != nil {
		return nil, fmt.Errorf("re-read durable guard pack state after CAS conflict: %w", err)
	}
	return s.resume(ctx, state)
}

func (s guardPackStartup) confirmBootstrap(ctx context.Context, lifecycle *guardhooks.PackLifecycle, expected guardhooks.PackRevision) (*guardhooks.PackLifecycle, error) {
	if _, durable := s.policy.(guardhooks.PolicyRevisionCAS); !durable {
		return lifecycle, nil
	}
	current, err := s.policy.ActiveGuardPackState(ctx)
	if err != nil {
		return nil, fmt.Errorf("confirm guard pack bootstrap: %w", err)
	}
	if current.Selection() == expected {
		return lifecycle, nil
	}
	if current.Revision <= expected.Revision {
		return nil, errors.New("guard pack bootstrap revision did not advance")
	}
	return s.resume(ctx, current)
}

// A selection can change while we read the manifests. Never publish a
// snapshot known to be stale, or loop forever during repeated activations.
func (s guardPackStartup) resume(ctx context.Context, state policystore.GuardPackState) (*guardhooks.PackLifecycle, error) {
	for range 3 {
		lifecycle, loadErr := s.loadSelection(state)
		if state.Revision == 0 && s.source == config.GuardPackStartupEnv {
			return lifecycle, loadErr
		}
		current, err := s.policy.ActiveGuardPackState(ctx)
		if err != nil {
			return nil, fmt.Errorf("confirm durable guard pack revision: %w", err)
		}
		if current.Selection() == state.Selection() {
			return lifecycle, loadErr
		}
		if current.Revision <= state.Revision {
			return nil, errors.New("durable guard pack revision did not advance")
		}
		state = current
	}
	return nil, errors.New("durable guard pack selection kept changing during startup")
}

func (s guardPackStartup) loadSelection(state policystore.GuardPackState) (*guardhooks.PackLifecycle, error) {
	mode := s.mode
	if state.ActiveVersion == coreDurableVersion {
		mode = s.builtinMode
	}
	lifecycle := guardhooks.NewPackLifecycleAtRevision(state.Selection(), mode, s.policy, s.verifier)
	sources, resolveErr := resolveDurableGuardPackSources(s.root, state.ActiveVersion, s.verifier)
	if resolveErr != nil {
		return s.unavailableSelection(lifecycle, state, resolveErr)
	}
	if len(sources) == 0 {
		if state.Revision == 0 && s.source == config.GuardPackStartupEnv {
			return s.unavailableSelection(lifecycle, state, nil)
		}
		return lifecycle, nil
	}
	if _, err := lifecycle.StageSources(sources); err != nil {
		return s.unavailableSelection(lifecycle, state, err)
	}
	if err := adoptWithPrior(lifecycle, s.log, s.mode, s.root, state, s.verifier); err != nil {
		return nil, err
	}
	s.log.Debug("loaded durable guard packs",
		"durable_active_version", state.ActiveVersion, "mode", s.mode)
	return lifecycle, nil
}

func (s guardPackStartup) unavailableSelection(lifecycle *guardhooks.PackLifecycle, state policystore.GuardPackState, reason error) (*guardhooks.PackLifecycle, error) {
	if state.Revision > 0 || state.ActiveManifestSHA256 != "" {
		return nil, fmt.Errorf("cannot load the pinned guard pack winner: %w", reason)
	}
	if s.source != config.GuardPackStartupEnv {
		return nil, fmt.Errorf("cannot load the stored guard pack: %w", reason)
	}
	s.log.Warn("guard pack startup lost the selection race — running with built-in guard hooks only",
		"durable_active_version", state.ActiveVersion, "reason", fmt.Sprint(reason))
	return lifecycle, nil
}

// loadDurablePrior resolves and loads the durable previous pack so a later
// rollback restores the real previous detectors. A pack that fails resolution
// or verification (including signature verification when a verifier is
// configured) is an error — the caller adopts the active pack as
// unrestorable instead of letting a rollback claim enforcement of a chain it
// does not have. The built-in chain needs no load and is handled by the
// caller.
func loadDurablePrior(mode guardhooks.Mode, packRoot, previous string, verifier guardhooks.SignatureVerifier) (*guardhooks.Hook, error) {
	sources, err := resolveDurableGuardPackSources(packRoot, previous, verifier)
	if err != nil {
		return nil, err
	}
	return guardhooks.LoadPackHookWithVerifier(mode, verifier, sources)
}

// adoptWithPrior publishes the staged candidate re-anchored to the durable
// record, loading the durable previous pack first so a rollback restores its
// real detectors. The built-in previous chain is always restorable — a nil
// prior hook tells the lifecycle the rollback restores the built-ins. An
// unloadable previous pack degrades to an unrestorable adopt (loud warning):
// the active chain keeps enforcing, while a rollback fails closed with an
// explicit error before the CAS — never serving the built-in chain under the
// previous pack's version label.
func adoptWithPrior(lifecycle *guardhooks.PackLifecycle, l *slog.Logger, mode guardhooks.Mode, packRoot string, state policystore.GuardPackState, verifier guardhooks.SignatureVerifier) error {
	previous := state.PreviousVersion
	if previous == "" || previous == coreDurableVersion {
		return lifecycle.AdoptStaged(previous, nil)
	}
	if state.Revision > 0 && state.PreviousManifestSHA256 == "" {
		return lifecycle.AdoptStagedUnrestorable(previous, errors.New("previous guard pack has no durable manifest hash"))
	}
	prior, err := loadDurablePrior(mode, packRoot, previous, verifier)
	if err == nil && state.PreviousManifestSHA256 != "" && prior.ManifestSHA256() != state.PreviousManifestSHA256 {
		err = errors.New("previous guard pack manifest does not match durable revision")
	}
	if err != nil {
		l.Warn("durable previous guard pack not usable on this surface — rollback will refuse until an activation re-anchors history",
			"previous_version", previous, "reason", err.Error())
		return lifecycle.AdoptStagedUnrestorable(previous, err)
	}
	return lifecycle.AdoptStaged(previous, prior)
}

// HydrateGuardPackLifecycle builds the admin process's guard-pack lifecycle
// READ-ONLY: the version identity is rebased onto the durable record and the
// durable active packs are staged + adopted (never activated) — together
// with the durable previous pack, so the activate and rollback routes CAS
// from the live durable versions and restore the real previous detectors
// right after a restart. The verifier resolved once by the admin startup
// applies to every hydrated manifest (nil keeps the fail-closed default). A
// hydration failure keeps the rebased lifecycle without an active hook:
// activation still works, rollback honestly answers "no active pack" until
// an activation is staged (fail-closed, never a half-claimed rollback). An
// unreadable coordination point is reported as an error — the caller keeps
// the routes unwired (503) instead of mounting a surface whose CAS
// preconditions are doomed.
func HydrateGuardPackLifecycle(ctx context.Context, pool *pgxpool.Pool, l *slog.Logger, mode guardhooks.Mode, packDir string, verifier guardhooks.SignatureVerifier) (GuardPackDurable, error) {
	cas := policystore.NewGuardPolicyCAS(pool)
	lifecycle, err := hydrateGuardPackLifecycle(ctx, cas, l, mode, packDir, verifier)
	return GuardPackDurable{Lifecycle: lifecycle, Policy: cas}, err
}

// hydrateGuardPackLifecycle is the pool-free hydration core (testable against
// a scripted coordination surface).
func hydrateGuardPackLifecycle(ctx context.Context, policy GuardPackPolicyStore, l *slog.Logger, mode guardhooks.Mode, packDir string, verifier guardhooks.SignatureVerifier) (*guardhooks.PackLifecycle, error) {
	state, err := policy.ActiveGuardPackState(ctx)
	if err != nil {
		return nil, err
	}
	current := state.Selection().Version
	lifecycle := guardhooks.NewPackLifecycleAtRevision(state.Selection(), mode, policy, verifier)
	if current == coreDurableVersion {
		// No durable pack activation (or rolled back to the built-in chain):
		// the lifecycle starts on the built-in identity with no active hook,
		// so rollback honestly answers "no active pack" until an activation
		// is staged.
		return lifecycle, nil
	}
	sources, resolveErr := resolveDurableGuardPackSources(packDir, state.ActiveVersion, verifier)
	if resolveErr == nil {
		_, resolveErr = lifecycle.StageSources(sources)
	}
	if resolveErr == nil {
		// Load the durable previous pack too: the rollback route must
		// restore the real previous detectors, not the built-in chain under
		// the previous version label. An unloadable previous degrades to an
		// unrestorable adopt (warned); rollback then answers an explicit
		// error until an activation re-anchors the history.
		resolveErr = adoptWithPrior(lifecycle, l, mode, packDir, state, verifier)
	}
	if resolveErr != nil {
		l.Warn("admin guard-pack lifecycle: durable active packs not usable on this surface — activate works, rollback answers 409 until an activation is staged",
			"active_version", state.ActiveVersion, "reason", resolveErr.Error())
		return lifecycle, nil
	}
	l.Info("admin guard-pack lifecycle hydrated from the durable policy state", "active_version", state.ActiveVersion)
	return lifecycle, nil
}

// resolveDurableGuardPackSources maps a durable active-version identity back
// to on-disk pack sources: "pack@version" (single) or the joined
// "id@version,id@version" multi-pack form — exactly the identity
// PackLifecycle.StagedVersion produces. "core" (the built-in chain) resolves
// to no sources. Each manifest is decoded under this surface's verifier (a
// declared signature without one fails closed here, so a signed durable pack
// is never resolved into a load path that could not verify it) and must
// declare exactly the requested identity, so a moved or rewritten pack
// directory fails resolution and the caller degrades loudly instead of
// enforcing the wrong pack.
func resolveDurableGuardPackSources(packRoot, identity string, verifier guardhooks.SignatureVerifier) ([]guardhooks.PackSource, error) {
	if strings.TrimSpace(identity) == "" {
		return nil, errors.New("empty durable guard pack identity")
	}
	if identity == coreDurableVersion {
		return nil, nil
	}
	if packRoot == "" {
		return nil, errors.New("YABANIN_GUARD_PACK_DIR is required for the stored guard pack")
	}
	var sources []guardhooks.PackSource
	seen := make(map[string]struct{})
	for _, part := range strings.Split(identity, ",") {
		packID, version, err := parseGuardPackIdentity(part)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[packID]; dup {
			continue
		}
		seen[packID] = struct{}{}
		source, err := readGuardPackSource(packRoot, packID, version, verifier)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func parseGuardPackIdentity(part string) (string, string, error) {
	packID, version, ok := strings.Cut(part, "@")
	if !ok || !guardhooks.ValidDurablePackID(packID) || !guardhooks.ValidDurablePackVersion(version) {
		return "", "", fmt.Errorf("malformed durable guard pack identity %q", part)
	}
	return packID, version, nil
}

func readGuardPackSource(packRoot, packID, version string, verifier guardhooks.SignatureVerifier) (guardhooks.PackSource, error) {
	manifestPath := filepath.Join(packRoot, packID, "manifest.json")
	manifest, err := os.ReadFile(manifestPath) // #nosec G304 -- packID is validated as a single clean path component; the root is operator-configured.
	if err != nil {
		return guardhooks.PackSource{}, fmt.Errorf("read manifest for durable pack %q: %w", packID, err)
	}
	decoded, err := guardhooks.DecodePackManifestWithVerifier(manifest, verifier)
	if err != nil {
		return guardhooks.PackSource{}, fmt.Errorf("decode manifest for durable pack %q: %w", packID, err)
	}
	if decoded.PackID != packID || decoded.PackVersion != version {
		return guardhooks.PackSource{}, fmt.Errorf("durable pack %s@%s not found on disk (manifest declares %s@%s)", packID, version, decoded.PackID, decoded.PackVersion)
	}
	return guardhooks.PackSource{Root: filepath.Dir(manifestPath), Manifest: manifest}, nil
}
