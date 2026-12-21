package config

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

const (
	maxServicesFile     = 256 << 10
	maxBindings         = 256
	packServicesLabel   = "pack services"
	packServicesFileEnv = "YABANIN_PACK_SERVICES_FILE"
)

// PackServicePricePin selects a row in an operator snapshot; the digest also pins its as-of date.
type PackServicePricePin struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	SHA256   string `json:"sha256"`
}

// Valid reports whether the row identity and snapshot digest are explicit and canonical.
func (p PackServicePricePin) Valid() bool {
	digest, ok := strings.CutPrefix(p.SHA256, "sha256:")
	return ok && packfile.ValidDigest(digest) && packfile.ValidID(p.Provider) && packfile.ValidID(p.Model)
}

// PackService is one startup-file binding to an external service: the endpoint
// a projected request may be sent to, the schema pins it must satisfy, and its caps.
type PackService struct {
	OrgID              string            `json:"org_id"`
	ID                 string            `json:"id"`
	Target             string            `json:"target"`
	Revision           string            `json:"revision"`
	Enabled            bool              `json:"enabled"`
	Method             string            `json:"method"`
	Origin             string            `json:"origin"`
	Path               string            `json:"path"`
	Operation          string            `json:"operation"`
	Purpose            string            `json:"purpose"`
	DataClass          string            `json:"data_class"`
	RecipientRole      string            `json:"recipient_role"`
	PermittedFields    []string          `json:"permitted_fields"`
	ProcessingLocation string            `json:"processing_location"`
	StorageLocation    string            `json:"storage_location"`
	EvidenceExpires    time.Time         `json:"evidence_expires"`
	Input              profile.SchemaPin `json:"input"`
	Output             profile.SchemaPin `json:"output"`
	CredentialRef      string            `json:"credential_ref"`
	SendTenantHeader   bool              `json:"send_tenant_header"`
	Deadline           time.Duration     `json:"-"`
	RequestByteCap     int               `json:"request_byte_cap"`
	ReplyByteCap       int               `json:"reply_byte_cap"`
	MaxInFlight        int               `json:"max_in_flight"`
	MaxCost            int64             `json:"-"` // Integer micro-USD.

	Price PackServicePricePin `json:"price,omitzero"`
}

// PackServices loads one startup snapshot. An unset path grants no bindings.
func (gw Gateway) PackServices() ([]PackService, error) {
	raw, err := startupFile(packServicesFileEnv, packServicesLabel)
	if err != nil || raw == nil {
		return nil, err
	}
	rows, err := decodePackServices(raw)
	if err != nil {
		return nil, err
	}
	allowed, err := gw.PackServiceAllowedOrigins()
	if err != nil {
		return nil, err
	}
	if err := refuseUnlistedPins(rows, allowed); err != nil {
		return nil, err
	}
	return rows, nil
}

// refuseUnlistedPins refuses a binding whose origin host is an IP literal unless the
// exact origin is allow-listed: a literal is an operator pin, never an ordinary target.
func refuseUnlistedPins(rows []PackService, allowed PackServiceAllowedOrigins) error {
	for i, b := range rows {
		if dial, literal := literalOriginDial(b.Origin); literal && !allowed.has(dial) {
			return fmt.Errorf("binding %d: origin %q is an IP literal; list the exact origin in %s", i, b.Origin, packServiceAllowedOriginsEnv)
		}
	}
	return nil
}

// startupFile reads the bounded regular file an absolute setting names. An unset
// setting installs nothing.
func startupFile(env, label string) ([]byte, error) {
	name := os.Getenv(env)
	if name == "" {
		return nil, nil
	}
	if !filepath.IsAbs(name) {
		return nil, errors.New(label + ": expected absolute file path")
	}
	return readStartupFile(label, name)
}

// readStartupFile opens the file below its parent directory as an os.Root, so
// a symlink swapped in at the configured path cannot redirect the read.
func readStartupFile(label, name string) (raw []byte, err error) {
	dir, base := filepath.Split(name)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	before, err := root.Lstat(base)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New(label + ": expected regular file")
	}
	f, err := root.Open(base)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		return nil, errors.New(label + ": file changed")
	}
	return io.ReadAll(io.LimitReader(f, maxServicesFile+1))
}

// PackServiceCredentialsDir is YABANIN_PACK_SERVICE_CREDENTIALS_DIR: an absolute
// directory holding one bearer token file per binding credential_ref.
func (Gateway) PackServiceCredentialsDir() string {
	return os.Getenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR")
}

func decodePackServices(raw []byte) ([]PackService, error) {
	if len(raw) > maxServicesFile {
		return nil, errors.New("pack services: file size limit")
	}
	var doc struct {
		Bindings []jsontext.Value `json:"bindings"`
	}
	if err := decodeStartupJSON(packServicesLabel, raw, &doc); err != nil {
		return nil, err
	}
	if doc.Bindings == nil || len(doc.Bindings) > maxBindings {
		return nil, errors.New("pack services: expected bounded bindings array")
	}
	seen := make(map[[2]string]bool, len(doc.Bindings))
	rows := make([]PackService, 0, len(doc.Bindings))
	for i, row := range doc.Bindings {
		b, err := decodeBinding(row)
		if err != nil {
			return nil, fmt.Errorf("binding %d: %w", i, err)
		}
		key := [2]string{b.OrgID, b.ID}
		if seen[key] {
			return nil, fmt.Errorf("binding %d: duplicate binding", i)
		}
		seen[key] = true
		rows = append(rows, b)
	}
	return rows, nil
}

func decodeBinding(row jsontext.Value) (PackService, error) {
	var wire struct {
		PackService
		Duration string `json:"deadline"`
		Cost     *int64 `json:"max_cost"`
	}
	if err := decodeStartupJSON(packServicesLabel, row, &wire); err != nil {
		return PackService{}, err
	}
	if wire.Cost == nil {
		return PackService{}, errors.New("expected explicit cost cap")
	}
	d, err := time.ParseDuration(wire.Duration)
	if err != nil {
		return PackService{}, errors.New("invalid deadline")
	}
	b := wire.PackService
	b.Deadline = d
	b.MaxCost = *wire.Cost
	return b, b.Validate()
}

// decodeStartupJSON refuses unknown and duplicate members under the file's label.
func decodeStartupJSON(label string, raw []byte, dst any) error {
	err := jsonv2.Unmarshal(raw, dst, jsonv2.RejectUnknownMembers(true))
	switch {
	case err == nil:
		return nil
	case errors.Is(err, jsontext.ErrDuplicateName):
		return errors.New(label + ": duplicate key")
	case errors.Is(err, jsonv2.ErrUnknownName):
		return errors.New(label + ": unknown member")
	default:
		return errors.New(label + ": invalid JSON or field type")
	}
}

// Validate reports whether every member is explicit, canonical and within its cap.
func (b PackService) Validate() error {
	if !canonicalOrg(b.OrgID) {
		return errors.New("expected canonical org UUID")
	}
	if err := b.validateIdentifiers(); err != nil {
		return err
	}
	for _, pin := range []profile.SchemaPin{b.Input, b.Output} {
		if !packfile.ValidID(pin.ID) || !packfile.ValidDigest(pin.SHA256) {
			return errors.New("invalid schema pin")
		}
	}
	if err := b.validateLimits(); err != nil {
		return err
	}
	return b.validateEndpoint()
}

// canonicalOrg reports whether s spells a non-nil UUID exactly as the gateway
// spells it, so a startup row cannot miss its organization over letter case.
func canonicalOrg(s string) bool {
	org, err := uuid.Parse(s)
	return err == nil && org != uuid.Nil && org.String() == s
}

func (b PackService) validateIdentifiers() error {
	for _, label := range []struct{ name, value string }{{"id", b.ID}, {"target", b.Target}, {"revision", b.Revision}, {"credential_ref", b.CredentialRef}, {"operation", b.Operation}, {"purpose", b.Purpose}, {"data_class", b.DataClass}, {"recipient_role", b.RecipientRole}} {
		if !packfile.ValidID(label.value) {
			return fmt.Errorf("invalid %s label", label.name)
		}
	}
	if len(b.PermittedFields) != 1 || !packfile.ValidID(b.PermittedFields[0]) {
		return errors.New("expected one permitted field")
	}
	if b.Price != (PackServicePricePin{}) && !b.Price.Valid() {
		return errors.New("invalid service price pin")
	}
	return nil
}

func (b PackService) validateLimits() error {
	switch {
	case b.Deadline <= 0 || b.Deadline > 30*time.Second:
		return errors.New("invalid deadline")
	case b.RequestByteCap <= 0 || b.RequestByteCap > 1<<20:
		return errors.New("invalid request byte cap")
	case b.ReplyByteCap <= 0 || b.ReplyByteCap > 1<<20:
		return errors.New("invalid reply byte cap")
	case b.MaxInFlight <= 0 || b.MaxInFlight > 64:
		return errors.New("invalid in-flight cap")
	case b.MaxCost < 0:
		return errors.New("invalid cost cap")
	}
	return nil
}

var literalPath = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)
var dnsLabel = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

func (b PackService) validateEndpoint() error {
	if b.Method != "POST" {
		return errors.New("expected POST method")
	}
	if !literalPath.MatchString(b.Path) || path.Clean(b.Path) != b.Path {
		return errors.New("expected exact absolute path")
	}
	_, err := parseServiceOrigin(b.Origin)
	return err
}

// parseServiceOrigin accepts an exact HTTPS origin: no path, userinfo, query or fragment.
func parseServiceOrigin(origin string) (*url.URL, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Path != "" {
		return nil, errors.New("expected HTTPS origin without path")
	}
	if u.User != nil {
		return nil, errors.New("origin userinfo forbidden")
	}
	if strings.ContainsAny(origin, "?#") {
		return nil, errors.New("origin query or fragment forbidden")
	}
	if err := validateServiceHost(u); err != nil {
		return nil, err
	}
	return u, nil
}

func validateServiceHost(u *url.URL) error {
	if strings.HasSuffix(u.Host, ":") {
		return errors.New("empty origin port")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return errors.New("invalid origin port")
		}
	}
	return validateOriginName(u.Hostname(), u.Host)
}

func validateOriginName(host, authority string) error {
	if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" && (!ip.Is6() || strings.HasPrefix(authority, "[")) {
		return nil
	}
	if len(host) > 253 || strings.Contains(authority, "[") {
		return errors.New("invalid origin host")
	}
	for _, part := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(part) {
			return errors.New("invalid origin host")
		}
	}
	return nil
}
