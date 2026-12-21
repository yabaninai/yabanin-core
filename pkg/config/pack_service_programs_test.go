package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	programPinOrg    = "aaa01111-1111-4111-8111-111111111111"
	programPinDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func programPinRow(org, path, region, digest string) string {
	return fmt.Sprintf(`{"org_id":%q,"path":%q,"region":%q,"sha256":%q}`, org, path, region, digest)
}

func programPinRows(count int) string {
	rows := make([]string, count)
	for i := range rows {
		rows[i] = programPinRow(programPinOrg, fmt.Sprintf("/packs/p%d.json", i), "GLOBAL", programPinDigest)
	}
	return `{"programs":[` + strings.Join(rows, ",") + `]}`
}

func loadProgramPins(t *testing.T, doc string) ([]PackServiceProgram, error) {
	t.Helper()
	name := filepath.Join(t.TempDir(), "programs.json")
	require.NoError(t, os.WriteFile(name, []byte(doc), 0600))
	t.Setenv("YABANIN_PACK_SERVICE_PROGRAMS_FILE", name)
	return (Gateway{}).PackServicePrograms()
}

func TestPackServiceProgramsPinInFileOrder(t *testing.T) {
	const other = "423e4567-e89b-42d3-a456-426614174003"
	rows, err := loadProgramPins(t, `{"programs":[`+strings.Join([]string{
		programPinRow(other, "/packs/b.json", "GLOBAL", programPinDigest),
		programPinRow(programPinOrg, "/packs/a.json", "US", programPinDigest),
		programPinRow(programPinOrg, "/packs/b.json", "GLOBAL", programPinDigest),
	}, ",")+`]}`)
	require.NoError(t, err)
	require.Equal(t, []PackServiceProgram{
		{other, "/packs/b.json", "GLOBAL", programPinDigest},
		{programPinOrg, "/packs/a.json", "US", programPinDigest},
		{programPinOrg, "/packs/b.json", "GLOBAL", programPinDigest},
	}, rows, "one file may serve several organizations, in the file's order")
}

func TestPackServiceProgramsUnsetPinsNothing(t *testing.T) {
	t.Setenv("YABANIN_PACK_SERVICE_PROGRAMS_FILE", "")
	rows, err := (Gateway{}).PackServicePrograms()
	require.NoError(t, err)
	require.Nil(t, rows)
	rows, err = loadProgramPins(t, `{"programs":[]}`)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestPackServiceProgramsRefuseInvalidPins(t *testing.T) {
	valid := programPinRow(programPinOrg, "/packs/a.json", "GLOBAL", programPinDigest)
	row := func(path, region, digest, org string) string {
		return programPinRow(org, path, region, digest)
	}
	for _, tc := range []struct{ name, doc, want string }{
		{"relative path", `{"programs":[` + row("packs/a.json", "GLOBAL", programPinDigest, programPinOrg) + `]}`, "expected absolute clean path"},
		{"unclean path", `{"programs":[` + row("/packs//a.json", "GLOBAL", programPinDigest, programPinOrg) + `]}`, "expected absolute clean path"},
		{"not a pack file", `{"programs":[` + row("/packs/a.txt", "GLOBAL", programPinDigest, programPinOrg) + `]}`, "expected absolute clean path"},
		{"empty pack id", `{"programs":[` + row("/packs/.json", "GLOBAL", programPinDigest, programPinOrg) + `]}`, "expected absolute clean path"},
		{"directory as path", `{"programs":[` + row("/packs/", "GLOBAL", programPinDigest, programPinOrg) + `]}`, "expected absolute clean path"},
		{"uppercase digest", `{"programs":[` + row("/packs/a.json", "GLOBAL", strings.Repeat("A", 64), programPinOrg) + `]}`, "lowercase SHA-256"},
		{"short digest", `{"programs":[` + row("/packs/a.json", "GLOBAL", "abcd", programPinOrg) + `]}`, "lowercase SHA-256"},
		{"prefixed digest", `{"programs":[` + row("/packs/a.json", "GLOBAL", "sha256:"+programPinDigest, programPinOrg) + `]}`, "lowercase SHA-256"},
		{"lowercase region", `{"programs":[` + row("/packs/a.json", "global", programPinDigest, programPinOrg) + `]}`, "expected profile region"},
		{"three-letter region", `{"programs":[` + row("/packs/a.json", "USA", programPinDigest, programPinOrg) + `]}`, "expected profile region"},
		{"uppercase org", `{"programs":[` + row("/packs/a.json", "GLOBAL", programPinDigest, strings.ToUpper(programPinOrg)) + `]}`, "canonical org UUID"},
		{"nil org", `{"programs":[` + row("/packs/a.json", "GLOBAL", programPinDigest, "00000000-0000-0000-0000-000000000000") + `]}`, "canonical org UUID"},
		{"duplicate pair", `{"programs":[` + valid + `,` + valid + `]}`, "program 1: duplicate program pin"},
		{"unknown member", `{"programs":[` + strings.Replace(valid, `"sha256"`, `"pin":"x","sha256"`, 1) + `]}`, "program 0: unknown member"},
		{"missing member", `{"programs":[{"org_id":"` + programPinOrg + `","path":"/packs/a.json","region":"GLOBAL"}]}`, "lowercase SHA-256"},
		{"duplicate key", `{"programs":[{"org_id":"` + programPinOrg + `","org_id":"` + programPinOrg + `","path":"/packs/a.json","region":"GLOBAL","sha256":"` + programPinDigest + `"}]}`, "duplicate key"},
		{"missing array", `{}`, "bounded programs array"},
		{"null array", `{"programs":null}`, "bounded programs array"},
		{"malformed", `{`, "invalid JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := loadProgramPins(t, tc.doc)
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "pack service programs: ", "the refusal names the startup file")
			require.Nil(t, rows)
		})
	}
}

func TestPackServiceProgramsFileBounds(t *testing.T) {
	const limit = 256 * 1024
	doc := `{"programs":[` + programPinRow(programPinOrg, "/packs/a.json", "GLOBAL", programPinDigest) + `]}`
	atLimit := doc + strings.Repeat(" ", limit-len(doc))
	rows, err := loadProgramPins(t, atLimit)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the size limit is inclusive")
	rows, err = loadProgramPins(t, atLimit+" ")
	require.ErrorContains(t, err, "file size limit")
	require.Nil(t, rows)
	rows, err = loadProgramPins(t, programPinRows(256))
	require.NoError(t, err)
	require.Len(t, rows, 256, "the row limit is inclusive")
	rows, err = loadProgramPins(t, programPinRows(257))
	require.ErrorContains(t, err, "bounded programs array")
	require.Nil(t, rows)
}

func TestPackServiceProgramsRefuseUnusableSetting(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	require.NoError(t, os.WriteFile(real, []byte(`{"programs":[]}`), 0600))
	link := filepath.Join(dir, "link.json")
	require.NoError(t, os.Symlink(real, link))
	for name, path := range map[string]string{
		"relative setting": "programs.json", "symlink": link, "directory": dir, "directory with slash": dir + string(filepath.Separator),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("YABANIN_PACK_SERVICE_PROGRAMS_FILE", path)
			rows, err := (Gateway{}).PackServicePrograms()
			require.ErrorContains(t, err, "pack service programs: ")
			require.Nil(t, rows)
		})
	}
}
