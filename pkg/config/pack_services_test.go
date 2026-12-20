package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const packServiceLimitRow = `{
	"org_id":"aaa01111-1111-4111-8111-111111111111",
	"id":"service-%d", "target":"node", "revision":"one", "enabled":true,
	"method":"POST", "origin":"https://a.example.test", "path":"/check",
	"operation":"chat_input_text", "purpose":"check", "data_class":"sample",
	"recipient_role":"processor", "permitted_fields":["prompt"],
	"processing_location":"SG", "storage_location":"SG", "evidence_expires":"2030-01-01T00:00:00Z",
	"input":{"id":"service.text-input.v1","sha256":"190dc6cb959c4f4d22d83a1ed04b34490f32b9d3cfbb27bf5f92a776e1632ef7"},
	"output":{"id":"service.findings.v1","sha256":"2f50aebc6ef16b10a443956dc6f7e47a1c42e31e7ae4d6d374094edb2b0fbfa5"},
	"credential_ref":"cred-a", "deadline":"100ms", "request_byte_cap":64,
	"reply_byte_cap":256, "max_in_flight":1, "max_cost":0
}`

func packServiceLimitDocument(count int) string {
	rows := make([]string, count)
	for i := range rows {
		rows[i] = fmt.Sprintf(packServiceLimitRow, i+1)
	}
	return `{"bindings":[` + strings.Join(rows, ",") + `]}`
}

func loadPackServiceLimitFixture(t *testing.T, doc string) ([]PackService, error) {
	t.Helper()
	name := filepath.Join(t.TempDir(), "services.json")
	require.NoError(t, os.WriteFile(name, []byte(doc), 0600))
	t.Setenv("YABANIN_PACK_SERVICES_FILE", name)
	return (Gateway{}).PackServices()
}

func TestPackServicesFileSizeLimit(t *testing.T) {
	const limit = 256 * 1024
	doc := packServiceLimitDocument(1)
	atLimit := doc + strings.Repeat(" ", limit-len(doc))
	t.Run("exact limit", func(t *testing.T) {
		rows, err := loadPackServiceLimitFixture(t, atLimit)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "service-1", rows[0].ID)
	})
	t.Run("one byte over", func(t *testing.T) {
		rows, err := loadPackServiceLimitFixture(t, atLimit+" ")
		require.ErrorContains(t, err, "file size limit")
		require.Nil(t, rows)
	})
}

func TestPackServicesRefusesNonRegularFile(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	require.NoError(t, os.WriteFile(real, []byte(packServiceLimitDocument(1)), 0600))
	link := filepath.Join(dir, "link.json")
	require.NoError(t, os.Symlink(real, link))
	for name, path := range map[string]string{"symlink": link, "directory": dir, "directory with slash": dir + string(filepath.Separator)} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("YABANIN_PACK_SERVICES_FILE", path)
			rows, err := (Gateway{}).PackServices()
			require.ErrorContains(t, err, "expected regular file")
			require.Nil(t, rows)
		})
	}
}

func TestPackServicesEntryLimit(t *testing.T) {
	t.Run("exact limit", func(t *testing.T) {
		rows, err := loadPackServiceLimitFixture(t, packServiceLimitDocument(256))
		require.NoError(t, err)
		require.Len(t, rows, 256)
		require.Equal(t, "service-256", rows[255].ID)
	})
	t.Run("one entry over", func(t *testing.T) {
		rows, err := loadPackServiceLimitFixture(t, packServiceLimitDocument(257))
		require.ErrorContains(t, err, "expected bounded bindings array")
		require.Nil(t, rows)
	})
}

func TestPackServicesPricePin(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	doc := packServiceLimitDocument(1)
	for _, tc := range []struct {
		name, pin string
		want      PackServicePricePin
		invalid   bool
	}{
		{name: "omitted"},
		{name: "valid", pin: fmt.Sprintf(`,"price":{"provider":"pack-service","model":"test-check","sha256":%q}`, digest), want: PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: digest}},
		{name: "digest missing", pin: `,"price":{"provider":"pack-service","model":"test-check"}`, invalid: true},
		{name: "invalid digest", pin: `,"price":{"provider":"pack-service","model":"test-check","sha256":"sha256:abcd"}`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := decodePackServices([]byte(strings.Replace(doc, `"max_cost":0`, `"max_cost":0`+tc.pin, 1)))
			if tc.invalid {
				require.ErrorContains(t, err, "invalid service price pin")
				require.Nil(t, rows)
				return
			}
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, tc.want, rows[0].Price)
		})
	}
}
