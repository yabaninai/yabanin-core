// Package asiapacks provides residency policy packs for Asian jurisdictions.
package asiapacks

import "github.com/reireirei/yabanin/pkg/policy"

// regionAllowed reports whether r is in the allowed jurisdiction list.
func regionAllowed(r policy.Region, allowed []policy.Region) bool {
	return policy.RegionIn(r, allowed)
}

// familyAllowed reports whether f is in the allowed model-family list.
func familyAllowed(f string, allowed []string) bool {
	return policy.FamilyIn(f, allowed)
}
