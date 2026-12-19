// Package library identifies installed program adapters reserved for offline use.
package library

func Contains(id string) bool {
	switch id {
	case "halal_bpjph", "carbon_brsr", "healthcare_phi", "finance_rbi", "defense_itar":
		return true
	}
	return false
}
