package policy

import (
	"fmt"
	"path"
	"strings"
	"time"
)

// NetworkEgressAllowlist: outbound only to the hosts a create lists, through a proxy (request
// images only).
const NetworkEgressAllowlist = "egress_allowlist"

// RequestImagesPolicy lets a create name its own image reference, profile and network instead
// of a registered image (opt-in; absent means images come only from the registry). Each
// create's choice is checked against it. Registry credentials come with the create, are used
// for that pull and never stored.
type RequestImagesPolicy struct {
	// AllowedRefs are the image references a create may name: exact refs, or patterns where a
	// trailing * matches any rest (e.g. "ghcr.io/acme/*"); "*" allows any.
	AllowedRefs []string `yaml:"allowed_refs"`
	// Profiles are the runtime profiles a create may choose; DefaultProfile is used when it
	// names none.
	Profiles       []string `yaml:"profiles"`
	DefaultProfile string   `yaml:"default_profile"`
	// Networks a create may choose: none, egress, egress_allowlist.
	Networks []string `yaml:"networks"`
	// MaxAllowlistHosts caps an egress_allowlist create's hosts (default 50).
	MaxAllowlistHosts int `yaml:"max_allowlist_hosts"`
	// Lifecycle times and policies, as for registered images.
	IdleStopTimeout         string `yaml:"idle_stop_timeout"`
	StoppedRetentionTimeout string `yaml:"stopped_retention_timeout"`
	AllowStopOnly           bool   `yaml:"allow_stop_only"`
	AllowPersistent         bool   `yaml:"allow_persistent"`
}

// RequestImagePrefix starts the internal names of request images; registered image names can't
// contain it.
const RequestImagePrefix = "req."

// RequestImageName is the internal image name for a request image on profile and network.
func RequestImageName(profile, network string) string {
	return RequestImagePrefix + profile + "." + network
}

// RefAllowed reports whether ref may be named in a create.
func (r *RequestImagesPolicy) RefAllowed(ref string) bool {
	if r == nil || strings.TrimSpace(ref) == "" {
		return false
	}
	for _, p := range r.AllowedRefs {
		switch {
		case p == "*":
			return true
		case strings.HasSuffix(p, "*") && strings.HasPrefix(ref, strings.TrimSuffix(p, "*")):
			return true
		case p == ref:
			return true
		default:
			if ok, _ := path.Match(p, ref); ok {
				return true
			}
		}
	}
	return false
}

func (r *RequestImagesPolicy) allows(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ProfileAllowed and NetworkAllowed check a create's choices.
func (r *RequestImagesPolicy) ProfileAllowed(p string) bool {
	return r != nil && r.allows(r.Profiles, p)
}
func (r *RequestImagesPolicy) NetworkAllowed(n string) bool {
	return r != nil && r.allows(r.Networks, n)
}

// MaxHosts is the allowlist cap.
func (r *RequestImagesPolicy) MaxHosts() int {
	if r == nil || r.MaxAllowlistHosts <= 0 {
		return 50
	}
	return r.MaxAllowlistHosts
}

func validateRequestImages(p ResourcePolicy) error {
	r := p.RequestImages
	if r == nil {
		return nil
	}
	if len(r.AllowedRefs) == 0 {
		return fmt.Errorf("%w: request_images.allowed_refs is required", ErrInvalidPolicy)
	}
	if len(r.Profiles) == 0 || len(r.Networks) == 0 {
		return fmt.Errorf("%w: request_images needs profiles and networks", ErrInvalidPolicy)
	}
	for _, name := range r.Profiles {
		profile, ok := p.Profiles[name]
		if !ok {
			return fmt.Errorf("%w: request_images: profile %q not found", ErrInvalidPolicy, name)
		}
		if !imageNamePattern.MatchString(RequestImageName(name, NetworkEgressAllowlist)) {
			return fmt.Errorf("%w: request_images: profile name %q is invalid", ErrInvalidPolicy, name)
		}
		if err := validateProfile(profile); err != nil {
			return fmt.Errorf("request_images profile %q: %w", name, err)
		}
	}
	if r.DefaultProfile == "" || !r.ProfileAllowed(r.DefaultProfile) {
		return fmt.Errorf("%w: request_images.default_profile must be one of its profiles", ErrInvalidPolicy)
	}
	for _, n := range r.Networks {
		switch n {
		case NetworkNone, NetworkEgress, NetworkEgressAllowlist:
		default:
			return fmt.Errorf("%w: request_images: network %q isn't none, egress or egress_allowlist", ErrInvalidPolicy, n)
		}
	}
	for field, v := range map[string]string{"idle_stop_timeout": r.IdleStopTimeout, "stopped_retention_timeout": r.StoppedRetentionTimeout} {
		if v == "" {
			continue
		}
		if d, err := time.ParseDuration(v); err != nil || d <= 0 {
			return fmt.Errorf("%w: request_images.%s must be a positive duration", ErrInvalidPolicy, field)
		}
	}
	return nil
}
