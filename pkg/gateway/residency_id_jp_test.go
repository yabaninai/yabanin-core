package cli

import (
	"bytes"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChatCompletions_ResidencyIDJP(t *testing.T) {
	const allow, deny = http.StatusOK, http.StatusForbidden
	type admissionExpectation struct {
		model                         string
		defaultStatus, overrideStatus int
	}
	packs := []struct {
		org, region, pack, oldList string
		requests                   []admissionExpectation
	}{
		{
			org: residencyAdmissionOrgID, region: "ID", pack: residencyTestID,
			oldList: `"allowed_jurisdictions": ["ID", "SG"]`,
			requests: []admissionExpectation{
				{"residency-id", allow, deny},
				{"residency-sg", allow, deny},
				{"residency-jp", deny, deny},
				{"residency-us", deny, allow},
			},
		},
		{
			org: residencyAdmissionOrgJP, region: "JP", pack: residencyTestJP,
			oldList: `"allowed_jurisdictions": ["JP"]`,
			requests: []admissionExpectation{
				{"residency-jp", allow, deny},
				{"residency-sg", deny, deny},
				{"residency-id", deny, deny},
				{"residency-us", deny, allow},
			},
		},
	}
	stageResidencyPackAssets(t)
	var calls atomic.Int32
	endpoint := residencyAdmissionUpstream(t, &calls)
	running := residencyAdmissionGateway(requireResidencyPackLoad(t, "", ""), endpoint)
	check := func(t *testing.T, gw *gateway, overriddenPack string) {
		t.Helper()
		for _, p := range packs {
			for _, req := range p.requests {
				status := req.defaultStatus
				if p.pack == overriddenPack {
					status = req.overrideStatus
				}
				residencyAdmissionCase{org: p.org, model: req.model, status: status, region: p.region, pack: p.pack}.check(t, gw, &calls)
			}
		}
	}
	t.Run("defaults", func(t *testing.T) { check(t, running, "") })
	for _, p := range packs {
		t.Run("override-"+p.pack, func(t *testing.T) {
			root := t.TempDir()
			original := readResidencyPackFixture(t, p.pack)
			oldList := []byte(p.oldList)
			require.Equal(t, 1, bytes.Count(original, oldList), "expected original allowlist in %s", p.pack)
			updated := bytes.Replace(original, oldList, []byte(`"allowed_jurisdictions": ["US"]`), 1)
			writeResidencyPackFixture(t, root, p.pack, updated)
			reg := requireResidencyPackLoad(t, root, residencyPackTestPin(p.pack, updated))
			restarted := residencyAdmissionGateway(reg, endpoint)
			t.Run("restarted", func(t *testing.T) { check(t, restarted, p.pack) })
			t.Run("running-snapshot", func(t *testing.T) { check(t, running, "") })
		})
	}
}
