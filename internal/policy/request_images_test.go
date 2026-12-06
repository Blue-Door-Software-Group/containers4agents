package policy

import "testing"

func TestRequestImagesPolicy(t *testing.T) {
	r := &RequestImagesPolicy{AllowedRefs: []string{"ghcr.io/acme/*", "node:22", "docker.io/library/python:3.*"}}
	for ref, ok := range map[string]bool{
		"ghcr.io/acme/dev:1": true, "ghcr.io/acme/team/x@sha256:ab": true, "ghcr.io/acmeevil/x:1": false,
		"node:22": true, "node:20": false, "docker.io/library/python:3.12": true, "": false,
	} {
		if r.RefAllowed(ref) != ok {
			t.Errorf("%q: want %v", ref, ok)
		}
	}
	var none *RequestImagesPolicy
	if none.RefAllowed("x") || none.ProfileAllowed("small") {
		t.Fatal("no policy allows nothing")
	}
}

func TestValidateRequestImages(t *testing.T) {
	base := Defaults()
	ok := base
	ok.RequestImages = &RequestImagesPolicy{AllowedRefs: []string{"*"}, Profiles: []string{base.ActiveProfile}, DefaultProfile: base.ActiveProfile, Networks: []string{"egress", "egress_allowlist"}}
	if err := Validate(ok); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for name, mut := range map[string]func(*RequestImagesPolicy){
		"no refs":          func(r *RequestImagesPolicy) { r.AllowedRefs = nil },
		"unknown profile":  func(r *RequestImagesPolicy) { r.Profiles = []string{"nope"}; r.DefaultProfile = "nope" },
		"bad default":      func(r *RequestImagesPolicy) { r.DefaultProfile = "other" },
		"bad network":      func(r *RequestImagesPolicy) { r.Networks = []string{"host"} },
		"bad idle timeout": func(r *RequestImagesPolicy) { r.IdleStopTimeout = "soon" },
	} {
		p := base
		cp := *ok.RequestImages
		mut(&cp)
		p.RequestImages = &cp
		if err := Validate(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	reg := ok
	reg.Images = map[string]ImageSpec{"req.sneaky": {Ref: "x"}}
	if err := Validate(reg); err == nil {
		t.Fatal("a registered image can't use the request-image prefix")
	}
}
