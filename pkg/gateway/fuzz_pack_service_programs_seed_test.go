package cli

// The pinned-program seeds fix how an operator pin is verified at startup and
// how it reaches the grant lookup: per-organization loading, the refusals that
// name the program, selection beside enabled verticals, and the runtime the
// production wiring installs from a pin instead of a vertical assignment.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

func fuzzSeedPackServicePrograms(f *fuzzSeedRegistrar) {
	sbGapDispatch(f,
		packServiceProgramsSeedPinsVerified,
		packServiceProgramsSeedSelection,
		packServiceProgramsSeedStartupGrant,
	)
}

// packServiceProgramsSeedPinsVerified covers loadPackServicePrograms: the good
// snapshot, an unset file, and every refusal naming the program or the startup
// file. The fuzzed text is what the changed file contains under an unchanged
// pin, and a setting that names no absolute file.
func packServiceProgramsSeedPinsVerified(t *testing.T, text string) {
	t.Helper()
	const org = packServiceTestOrg
	scan, scanPin := writeProgramFile(t, "scan.check.profile", packServiceProgramDocument("scan.check.profile", "scan.check", "marker", "mandatory", "5s"))
	local, localPin := writeProgramFile(t, "local_only.profile", packServiceSeedLocalProgram)
	regionPath, regionPin := writeProgramFile(t, "scan.check.profile", packServiceProgramDocument("scan.check.profile", "scan.check", "marker", "mandatory", "5s"))
	high := strings.NewReplacer(`"scan.check.profile"`, `"high.profile"`,
		`"remote_evaluate","min_major":1,"max_major":1`, `"remote_evaluate","min_major":3,"max_major":4`).Replace(packServiceProgramDocument("scan.check.profile", "scan.check", "marker", "mandatory", "5s"))
	highPath, highPin := writeProgramFile(t, "high.profile", high)
	marker := filepath.Join(verticalTestEnv(t), educationID+".json")
	pinPrograms(t, programPin(org, local, "GLOBAL", localPin), programPin(packServiceSecondOrg, scan, "GLOBAL", scanPin), programPin(org, scan, "GLOBAL", scanPin))
	pinned, err := loadPins(t)
	require.NoError(t, err)
	require.Equal(t, []string{"", "scan.check"}, packServiceCheckIDs(pinned[org]), "file order, with a program without a check kept")
	require.Equal(t, []string{"scan.check"}, packServiceCheckIDs(pinned[packServiceSecondOrg]), "one file serves several organizations")
	t.Setenv("YABANIN_PACK_SERVICE_PROGRAMS_FILE", "")
	pinned, err = loadPins(t)
	require.NoError(t, err)
	require.Empty(t, pinned, "an unset file pins nothing")

	for _, tc := range []struct {
		name    string
		row     string
		arrange func(*testing.T)
		want    error
		reason  string
	}{
		{name: "changed file under the same pin", row: programPin(org, scan, "GLOBAL", scanPin), want: profile.ErrDigestMismatch,
			arrange: func(t *testing.T) { t.Helper(); require.NoError(t, os.WriteFile(scan, []byte(text), 0o600)) }},
		{name: "region mismatch", row: programPin(org, regionPath, "US", regionPin), want: profile.ErrInvalid},
		{name: "missing file", row: programPin(org, filepath.Join(t.TempDir(), "absent.profile.json"), "GLOBAL", scanPin), want: profile.ErrUnavailable},
		{name: "capability above the host", row: programPin(org, highPath, "GLOBAL", highPin), want: profile.ErrCapability, reason: "remote_evaluate requires [3,4]"},
		{name: "profile without a program", row: programPin(org, marker, "US", educationDigest), want: profile.ErrCapability},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.arrange != nil {
				tc.arrange(t)
			}
			pinPrograms(t, tc.row)
			pinned, err := loadPins(t)
			require.Nil(t, pinned, "a refused pin installs nothing")
			require.ErrorIs(t, err, tc.want)
			require.ErrorContains(t, err, "pack service programs: organization "+org+": ", "the refusal names the organization and its program")
			require.ErrorContains(t, err, tc.reason)
		})
	}

	unusable := filepath.Join(t.TempDir(), "programs.json")
	require.NoError(t, os.WriteFile(unusable, []byte(`{"programs":[{"org_id":"not-a-uuid"}]}`), 0o600))
	for _, tc := range []struct{ name, setting, reason string }{
		{name: "relative path", setting: text, reason: "expected absolute file path"},
		{name: "invalid document", setting: unusable, reason: "program 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("YABANIN_PACK_SERVICE_PROGRAMS_FILE", tc.setting)
			pinned, err := loadPins(t)
			require.Nil(t, pinned, "an unusable startup file pins nothing")
			require.ErrorContains(t, err, "pack service programs: "+tc.reason)
		})
	}
}

// packServiceProgramsSeedSelection covers packServiceSelection and
// packServiceEnabledCheck: a pin selects for its own organization only, beside
// or against an enabled vertical. The fuzzed text is a foreign organization.
func packServiceProgramsSeedSelection(t *testing.T, text string) {
	t.Helper()
	const org = packServiceTestOrg
	scan, scanPin := writeProgramFile(t, "scan.check.profile", packServiceProgramDocument("scan.check.profile", "scan.check", "marker", "mandatory", "5s"))
	pinPrograms(t, programPin(org, scan, "GLOBAL", scanPin))
	pinned, err := loadPins(t)
	require.NoError(t, err)
	selected, err := packServiceSelection(nil, pinned, org)
	require.NoError(t, err)
	require.Equal(t, "scan.check", selected.decl.ID, "the pinned organization is selected without any vertical")
	require.Equal(t, []string{"marker"}, selected.types)
	foreign, err := packServiceSelection(nil, pinned, text)
	require.NoError(t, err)
	require.Equal(t, packServiceAssignment{}, foreign)

	// A program without a check is skipped after a check, and selects nothing alone.
	local, localPin := writeProgramFile(t, "local_only.profile", packServiceSeedLocalProgram)
	pinPrograms(t, programPin(org, scan, "GLOBAL", scanPin), programPin(org, local, "GLOBAL", localPin))
	withLocal, err := loadPins(t)
	require.NoError(t, err)
	require.Equal(t, []string{"scan.check", ""}, packServiceCheckIDs(withLocal[org]))
	skipped, err := packServiceSelection(nil, withLocal, org)
	require.NoError(t, err)
	require.Equal(t, "scan.check", skipped.decl.ID, "a program without a check neither selects nor makes the choice ambiguous")
	pinPrograms(t, programPin(org, local, "GLOBAL", localPin))
	onlyLocal, err := loadPins(t)
	require.NoError(t, err)
	unchosen, err := packServiceSelection(nil, onlyLocal, org)
	require.NoError(t, err)
	require.Equal(t, packServiceAssignment{}, unchosen)

	none, err := packServiceEnabledCheck(nil, org)
	require.NoError(t, err)
	require.Equal(t, packServiceAssignment{}, none)
	vertical := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	vertical.assign(t, org, "scan.check", "marker", "mandatory", "5s")
	plain := &rt04MaskVertical{}
	require.NoError(t, vertical.gw.verticalReg.Register(plain))
	require.NoError(t, vertical.gw.verticalReg.EnableFor(org, plain.ID()))
	enabled, err := packServiceEnabledCheck(vertical.gw.verticalReg, org)
	require.NoError(t, err)
	require.Equal(t, "scan.check", enabled.decl.ID, "a pack without a program is skipped")
	_, err = packServiceSelection(vertical.gw.verticalReg, pinned, org)
	require.ErrorIs(t, err, errPackServiceAmbiguous, "a vertical check and a pinned check cannot both serve one organization")

	assignments, err := packServiceAssignments(nil, pinned, []config.PackService{{OrgID: org}, {OrgID: text}})
	require.NoError(t, err)
	require.Equal(t, map[string]packServiceAssignment{org: selected}, assignments)
	_, err = packServiceAssignments(nil, pinned, []config.PackService{{OrgID: text}})
	require.NoError(t, err)
}

// packServiceProgramsSeedStartupGrant covers loadPackServiceAssignments and
// buildPackServiceRuntime with a pin instead of a vertical assignment, through
// the production loader and then the production wiring.
func packServiceProgramsSeedStartupGrant(t *testing.T, _ string) {
	t.Helper()
	path, pin := writeProgramFile(t, "scan.check.profile", packServiceProgramDocument("scan.check.profile", "scan.check", "marker", "mandatory", "5s"))
	pinPrograms(t, programPin(packServiceTestOrg, path, "GLOBAL", pin))
	c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	c.bind(packServiceTestOrg, "scan.check", "5s")
	require.NoError(t, c.install(t, c.document(), nil))
	require.Equal(t, "scan.check", c.gw.packServices.assignments[packServiceTestOrg].decl.ID)
	require.Nil(t, c.gw.verticalReg, "a pinned program is never registered as a vertical")

	other := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	other.bind(packServiceSecondOrg, "scan.check", "5s")
	require.ErrorContains(t, other.install(t, other.document(), nil), "exceeds grant", "a binding for an organization without a pin has no grant")
	require.Nil(t, other.gw.packServices)
	require.Len(t, other.gw.packPrograms, 1, "the pins are verified independently of the bindings")

	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
	services := filepath.Join(t.TempDir(), "services.json")
	require.NoError(t, os.WriteFile(services, []byte(`{"bindings":[`+packServiceBindingRow(packServiceTestOrg, "scan.check", "https://scan.example.test", "5s", "")+`]}`), 0o600))
	credentials := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(credentials, packServiceAuthRef), []byte("sample-token"), 0o600))
	t.Setenv("YABANIN_PACK_SERVICES_FILE", services)
	t.Setenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR", credentials)
	cfg := newGatewayConfig("header", "startup-test-key", "")
	gw, err := buildGateway(cfg, nil, nil, fuzzDiscardLogger(), t.Context(), JWTWiring{}, CircuitScopeWiring{})
	require.ErrorIs(t, err, profile.ErrDigestMismatch)
	require.ErrorContains(t, err, path, "the failure names the program")
	require.Nil(t, gw, "startup fails instead of serving a partially installed assignment")
}
