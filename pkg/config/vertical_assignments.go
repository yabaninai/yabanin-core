package config

import (
	"errors"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/reireirei/yabanin/internal/packfile"
)

const (
	verticalAssignmentsEnv = "YABANIN_VERTICAL_ASSIGNMENTS"
	maxVerticalAssignments = 256
	maxAssignmentBytes     = 36 + 1 + packfile.MaxIDBytes + 1 + packfile.DigestLen
)

var errVerticalAssignment = errors.New(verticalAssignmentsEnv + " requires unique organization UUID and pack ID pairs with lowercase SHA-256 digests")

// VerticalAssignment approves one profile revision for one organization.
type VerticalAssignment struct {
	OrgID  string
	PackID string
	Digest string
}

// VerticalAssignments returns the startup order. An empty setting enables no profiles.
func (Gateway) VerticalAssignments() ([]VerticalAssignment, error) {
	raw := os.Getenv(verticalAssignmentsEnv)
	if raw == "" {
		return nil, nil
	}
	if len(raw) > maxVerticalAssignments*(maxAssignmentBytes+1)-1 || strings.Count(raw, ",") >= maxVerticalAssignments {
		return nil, errors.New(verticalAssignmentsEnv + " exceeds the limit of 256 assignments")
	}
	var result []VerticalAssignment
	seen := make(map[[2]string]bool)
	for entry := range strings.SplitSeq(raw, ",") {
		binding, err := parseVerticalAssignment(entry)
		if err != nil {
			return nil, err
		}
		key := [2]string{binding.OrgID, binding.PackID}
		if seen[key] {
			return nil, errVerticalAssignment
		}
		seen[key] = true
		result = append(result, binding)
	}
	return result, nil
}

func parseVerticalAssignment(entry string) (VerticalAssignment, error) {
	org, ref, _ := strings.Cut(entry, "=")
	id, digest, _ := strings.Cut(ref, "@")
	uid, err := uuid.Parse(org)
	if err != nil || uid == uuid.Nil || uid.String() != org || !packfile.ValidID(id) || !packfile.ValidDigest(digest) {
		return VerticalAssignment{}, errVerticalAssignment
	}
	return VerticalAssignment{OrgID: org, PackID: id, Digest: digest}, nil
}
