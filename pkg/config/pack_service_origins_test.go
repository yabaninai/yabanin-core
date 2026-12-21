package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPackServiceAllowedOriginsRefusals(t *testing.T) {
	for _, tc := range []struct{ entry, reason string }{
		{"https://*.example.test", "wildcard"}, {"https://example.test:8443/check", "path"}, {"https://example.test:8443/", "path"},
		{"https://secret@example.test:8443", "userinfo"}, {"http://example.test:8443", "HTTPS"}, {"https://example.test:8443?", "query"},
		{"https://example.test:8443#f", "fragment"}, {"https://example.test:0", "port"}, {"https://", "host"}, {"", "expected an origin"},
	} {
		allowed, err := ParsePackServiceAllowedOrigins("https://127.0.0.1:8443," + tc.entry)
		require.ErrorContains(t, err, tc.reason, tc.entry)
		require.ErrorContains(t, err, "YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", tc.entry)
		require.Equal(t, PackServiceAllowedOrigins{}, allowed, tc.entry)
	}
	_, err := ParsePackServiceAllowedOrigins(strings.Repeat("https://10.0.0.1,", maxAllowedOrigins) + "https://10.0.0.2")
	require.ErrorContains(t, err, "exceeds the limit")
}

func TestPackServiceAllowedOriginsAdmitExactDial(t *testing.T) {
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", "https://127.0.0.1:8443, https://[::1]:8443 ,https://Service.Example.test,https://[::ffff:7f00:1]:9443")
	allowed, err := (Gateway{}).PackServiceAllowedOrigins()
	require.NoError(t, err)
	for _, addr := range []string{"127.0.0.1:8443", "[::1]:8443", "service.example.test:443", "SERVICE.EXAMPLE.TEST:443", "[::ffff:127.0.0.1]:9443"} {
		require.True(t, allowed.AdmitsDial(addr), addr)
	}
	for _, addr := range []string{"127.0.0.1:443", "127.0.0.2:8443", "[::1]:8444", "service.example.test:8443", "other.example.test:443", "127.0.0.1", ""} {
		require.False(t, allowed.AdmitsDial(addr), addr)
	}
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", "")
	none, err := (Gateway{}).PackServiceAllowedOrigins()
	require.NoError(t, err)
	require.False(t, none.AdmitsDial("127.0.0.1:8443"))
}

// A listed name is matched by AdmitsDial and still never handed to a dialer that waives the guard.
func TestPackServiceAllowedOriginsPinLiteralDialsOnly(t *testing.T) {
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", "https://127.0.0.1:8443, https://[::1]:8443 ,https://Service.Example.test")
	allowed, err := (Gateway{}).PackServiceAllowedOrigins()
	require.NoError(t, err)
	for _, addr := range []string{"127.0.0.1:8443", "[::1]:8443"} {
		require.True(t, allowed.AdmitsLiteralDial(addr), addr)
	}
	for _, addr := range []string{"service.example.test:443", "SERVICE.EXAMPLE.TEST:443"} {
		require.True(t, allowed.AdmitsDial(addr), "listed: "+addr)
		require.False(t, allowed.AdmitsLiteralDial(addr), "a listed name is not a pin: "+addr)
	}
	for _, addr := range []string{"127.0.0.1:443", "127.0.0.2:8443", "[::1]:8444", "10.0.0.1:8443", "127.0.0.1", ""} {
		require.False(t, allowed.AdmitsLiteralDial(addr), addr)
	}
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", "")
	none, err := (Gateway{}).PackServiceAllowedOrigins()
	require.NoError(t, err)
	require.False(t, none.AdmitsLiteralDial("127.0.0.1:8443"))
}

func TestPackServicesLiteralOriginAdmittedOnlyWhenListed(t *testing.T) {
	const literal = "https://127.0.0.1:8443"
	const refusal = `binding 0: origin "` + literal + `" is an IP literal; list the exact origin in YABANIN_PACK_SERVICE_ALLOWED_ORIGINS`
	document := strings.ReplaceAll(packServiceLimitDocument(1), "https://a.example.test", literal)
	// The exact origin is required: another port or host admits nothing, nor does a name.
	for _, listed := range []string{"", "https://127.0.0.1:443", "https://127.0.0.2:8443", "https://a.example.test"} {
		t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", listed)
		rows, err := loadPackServiceLimitFixture(t, document)
		require.ErrorContains(t, err, refusal, listed)
		require.Nil(t, rows, listed)
	}
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", "https://a.example.test, "+literal)
	rows, err := loadPackServiceLimitFixture(t, document)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, literal, rows[0].Origin)
	// One spelling per address and port: an omitted port is 443, and an IPv6 literal is netip's form.
	for listed, origin := range map[string]string{
		"https://10.0.0.5:443": "https://10.0.0.5", "https://[::1]:8443": "https://[0:0:0:0:0:0:0:1]:8443",
	} {
		t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", listed)
		rows, err := loadPackServiceLimitFixture(t, strings.ReplaceAll(packServiceLimitDocument(1), "https://a.example.test", origin))
		require.NoError(t, err, origin)
		require.Equal(t, origin, rows[0].Origin)
	}
	// A name needs no entry, but a malformed list still refuses the whole snapshot.
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", "https://*.example.test")
	rows, err = loadPackServiceLimitFixture(t, packServiceLimitDocument(1))
	require.ErrorContains(t, err, "wildcard")
	require.Nil(t, rows)
}
