package cli

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// writeProgramFile stores a raw program document as <packID>.json and returns its
// absolute path with the lowercase SHA-256 an operator would pin.
func writeProgramFile(t *testing.T, packID, raw string) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), packID+".json")
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
	return path, fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
}

func programPin(org, path, region, digest string) string {
	return fmt.Sprintf(`{"org_id":%q,"path":%q,"region":%q,"sha256":%q}`, org, path, region, digest)
}

// pinPrograms points the startup variable at a programs file holding the rows.
func pinPrograms(t *testing.T, rows ...string) {
	t.Helper()
	name := filepath.Join(t.TempDir(), "programs.json")
	require.NoError(t, os.WriteFile(name, []byte(`{"programs":[`+strings.Join(rows, ",")+`]}`), 0o600))
	t.Setenv("YABANIN_PACK_SERVICE_PROGRAMS_FILE", name)
}

func loadPins(t *testing.T) (packServicePrograms, error) {
	t.Helper()
	return loadPackServicePrograms(config.Gateway{}, fuzzDiscardLogger())
}

func packServiceCheckIDs(programs []*profile.Program) []string {
	out := make([]string, len(programs))
	for i, p := range programs {
		out[i] = p.ServiceCheck()
	}
	return out
}

func TestPackServiceProgramsPinPerOrganizationInFileOrder(t *testing.T) {
	const org = packServiceTestOrg
	scan, scanPin := writeProgramFile(t, "scan.check.profile", packServiceProgramDocument("scan.check.profile", "scan.check", "marker", "mandatory", "5s"))
	audit, auditPin := writeProgramFile(t, "audit.check.profile", packServiceProgramDocument("audit.check.profile", "audit.check", "audit-term", "advisory", "5s"))
	pinPrograms(t, programPin(packServiceSecondOrg, scan, "GLOBAL", scanPin), programPin(org, audit, "GLOBAL", auditPin), programPin(org, scan, "GLOBAL", scanPin))
	pinned, err := loadPins(t)
	require.NoError(t, err)
	require.Len(t, pinned, 2)
	require.Equal(t, []string{"audit.check", "scan.check"}, packServiceCheckIDs(pinned[org]), "an organization keeps the file order")
	require.Equal(t, []string{"scan.check"}, packServiceCheckIDs(pinned[packServiceSecondOrg]), "one file serves several organizations")
	require.NotSame(t, pinned[org][1], pinned[packServiceSecondOrg][0], "each organization holds its own program instance")

	t.Setenv("YABANIN_PACK_SERVICE_PROGRAMS_FILE", "")
	pinned, err = loadPins(t)
	require.NoError(t, err)
	require.Empty(t, pinned, "an unset file pins nothing")
}

func TestPackServiceProgramsRefuseUnusablePins(t *testing.T) {
	const org = packServiceTestOrg
	scan := packServiceProgramDocument("scan.check.profile", "scan.check", "marker", "mandatory", "5s")
	for _, tc := range []struct {
		name      string
		raw       string
		region    string
		changedTo string
		want      error
		reason    string
	}{
		{name: "changed file under the same pin", raw: scan, region: "GLOBAL", changedTo: scan + "\n", want: profile.ErrDigestMismatch},
		{name: "region differs from the document", raw: scan, region: "US", want: profile.ErrInvalid},
		{name: "pack id differs from the file name", raw: strings.Replace(scan, `"scan.check.profile"`, `"other.profile"`, 1), region: "GLOBAL", want: profile.ErrInvalid},
		{name: "capability above the host", raw: strings.Replace(scan, `"remote_evaluate","min_major":1,"max_major":1`, `"remote_evaluate","min_major":3,"max_major":4`, 1),
			region: "GLOBAL", want: profile.ErrCapability, reason: "remote_evaluate requires [3,4]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, pin := writeProgramFile(t, "scan.check.profile", tc.raw)
			if tc.changedTo != "" {
				require.NoError(t, os.WriteFile(path, []byte(tc.changedTo), 0o600))
			}
			pinPrograms(t, programPin(org, path, tc.region, pin))
			pinned, err := loadPins(t)
			require.Nil(t, pinned, "a refused pin installs nothing")
			require.ErrorIs(t, err, tc.want)
			require.ErrorContains(t, err, path, "the refusal names the program")
			require.ErrorContains(t, err, org)
			require.ErrorContains(t, err, tc.reason)
		})
	}
	t.Run("missing file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "scan.check.profile.json")
		pinPrograms(t, programPin(org, path, "GLOBAL", strings.Repeat("a", 64)))
		pinned, err := loadPins(t)
		require.Nil(t, pinned)
		require.ErrorIs(t, err, profile.ErrUnavailable)
		require.ErrorContains(t, err, path)
	})
	t.Run("profile without a program", func(t *testing.T) {
		path := filepath.Join(verticalTestEnv(t), educationID+".json")
		pinPrograms(t, programPin(org, path, "US", educationDigest))
		pinned, err := loadPins(t)
		require.Nil(t, pinned)
		require.ErrorIs(t, err, profile.ErrCapability, "a marker-based profile is a mismatched pin")
		require.ErrorContains(t, err, path)
	})
	t.Run("invalid startup file", func(t *testing.T) {
		name := filepath.Join(t.TempDir(), "programs.json")
		require.NoError(t, os.WriteFile(name, []byte(`{"programs":[{"org_id":"not-a-uuid"}]}`), 0o600))
		t.Setenv("YABANIN_PACK_SERVICE_PROGRAMS_FILE", name)
		pinned, err := loadPins(t)
		require.Nil(t, pinned)
		require.ErrorContains(t, err, "pack service programs: program 0")
	})
}

func TestPackServiceSelectionConsultsPinnedPrograms(t *testing.T) {
	const org = packServiceTestOrg
	scan, scanPin := writeProgramFile(t, "scan.check.profile", packServiceProgramDocument("scan.check.profile", "scan.check", "marker", "mandatory", "5s"))
	pinPrograms(t, programPin(org, scan, "GLOBAL", scanPin))
	pinned, err := loadPins(t)
	require.NoError(t, err)

	selected, err := packServiceSelection(nil, pinned, org)
	require.NoError(t, err)
	require.Equal(t, "scan.check", selected.decl.ID, "the pinned organization is selected without any vertical")
	require.Equal(t, []string{"marker"}, selected.types)
	require.Equal(t, "remote_evaluate", selected.decl.Capability)
	other, err := packServiceSelection(nil, pinned, packServiceSecondOrg)
	require.NoError(t, err)
	require.Equal(t, packServiceAssignment{}, other, "another organization has nothing selected")

	vertical := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	vertical.assign(t, org, "scan.check", "marker", "mandatory", "5s")
	_, err = packServiceSelection(vertical.gw.verticalReg, pinned, org)
	require.ErrorIs(t, err, errPackServiceAmbiguous, "a vertical check and a pinned check cannot both serve one organization")

	local, localPin := writeProgramFile(t, "local_only.profile", packServiceSeedLocalProgram)
	pinPrograms(t, programPin(org, local, "GLOBAL", localPin), programPin(org, scan, "GLOBAL", scanPin))
	pinned, err = loadPins(t)
	require.NoError(t, err, "loading admits both programs; selection decides")
	require.Equal(t, []string{"", "scan.check"}, packServiceCheckIDs(pinned[org]))
	selected, err = packServiceSelection(nil, pinned, org)
	require.NoError(t, err)
	require.Equal(t, "scan.check", selected.decl.ID, "a program without a check selects nothing")

	audit, auditPin := writeProgramFile(t, "audit.check.profile", packServiceProgramDocument("audit.check.profile", "audit.check", "audit-term", "advisory", "5s"))
	pinPrograms(t, programPin(org, audit, "GLOBAL", auditPin), programPin(org, scan, "GLOBAL", scanPin))
	both, err := loadPins(t)
	require.NoError(t, err)
	_, err = packServiceSelection(nil, both, org)
	require.ErrorIs(t, err, errPackServiceAmbiguous, "two pinned checks for one organization are refused")
	rows := []config.PackService{{OrgID: org}, {OrgID: packServiceSecondOrg}}
	assignments, err := packServiceAssignments(nil, pinned, rows)
	require.NoError(t, err)
	require.Equal(t, map[string]packServiceAssignment{org: selected}, assignments, "only the pinned organization receives an assignment")
}

func TestPackServicePinnedProgramGrantsBindingWithoutVerticalAssignment(t *testing.T) {
	path, pin := writeProgramFile(t, "scan.check.profile", packServiceProgramDocument("scan.check.profile", "scan.check", "marker", "mandatory", "5s"))
	pinPrograms(t, programPin(packServiceTestOrg, path, "GLOBAL", pin))

	c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	c.bind(packServiceTestOrg, "scan.check", "5s")
	require.NoError(t, c.install(t, c.document(), nil))
	installed := c.gw.packServices.assignments[packServiceTestOrg]
	require.Equal(t, "scan.check", installed.decl.ID)
	require.Equal(t, []string{"marker"}, installed.types)
	binding, err := c.gw.packServices.services.ResolveService(t.Context(), packServiceTestOrg, "scan.check")
	require.NoError(t, err)
	require.Equal(t, packServiceAuthRef, binding.CredentialRef)
	require.Nil(t, c.gw.verticalReg, "a pinned program is never registered as a vertical")

	other := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	other.bind(packServiceSecondOrg, "scan.check", "5s")
	require.ErrorContains(t, other.install(t, other.document(), nil), "exceeds grant", "a binding for an organization without a pin has no grant")
	require.Nil(t, other.gw.packServices)
	require.Len(t, other.gw.packPrograms, 1, "the pins themselves are verified independently of the bindings")
}

func TestPackServicePinnedStartupThroughBuildGateway(t *testing.T) {
	path, pin := writeProgramFile(t, "scan.check.profile", packServiceProgramDocument("scan.check.profile", "scan.check", "marker", "mandatory", "5s"))
	pinPrograms(t, programPin(packServiceTestOrg, path, "GLOBAL", pin))
	services := filepath.Join(t.TempDir(), "services.json")
	require.NoError(t, os.WriteFile(services, []byte(`{"bindings":[`+packServiceBindingRow(packServiceTestOrg, "scan.check", "https://scan.example.test", "5s", "")+`]}`), 0o600))
	credentials := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(credentials, packServiceAuthRef), []byte("sample-token"), 0o600))
	t.Setenv("YABANIN_PACK_SERVICES_FILE", services)
	t.Setenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR", credentials)
	cfg := newGatewayConfig("header", "startup-test-key", "")
	build := func(t *testing.T) (*gateway, error) {
		t.Helper()
		return buildGateway(cfg, nil, nil, fuzzDiscardLogger(), t.Context(), JWTWiring{}, CircuitScopeWiring{})
	}
	t.Run("pin authorizes the binding", func(t *testing.T) {
		gw, err := build(t)
		require.NoError(t, err)
		require.Equal(t, "scan.check", gw.packServices.assignments[packServiceTestOrg].decl.ID)
		require.Len(t, gw.packPrograms[packServiceTestOrg], 1)
		require.Nil(t, gw.verticalReg, "without a database there is no vertical registry, and the pin needs none")
	})
	t.Run("pin without bindings installs no runtime", func(t *testing.T) {
		t.Setenv("YABANIN_PACK_SERVICES_FILE", "")
		gw, err := build(t)
		require.NoError(t, err)
		require.Nil(t, gw.packServices)
		require.Len(t, gw.packPrograms[packServiceTestOrg], 1, "the pins are still verified")
	})
	t.Run("changed program stops startup", func(t *testing.T) {
		require.NoError(t, os.WriteFile(path, []byte(`{"schema_version":"vertical.profile.v1"}`), 0o600))
		gw, err := build(t)
		require.Nil(t, gw, "startup fails instead of serving a partially installed assignment")
		require.ErrorIs(t, err, profile.ErrDigestMismatch)
		require.ErrorContains(t, err, path, "the failure names the program")
	})
}
