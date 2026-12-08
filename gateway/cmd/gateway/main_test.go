package main

import (
	"strings"
	"testing"
)

func TestStorageConfig(t *testing.T) {
	base := config{
		s3Region: "garage", pagesBucket: "pages", artifactsBucket: "artifacts",
	}
	// No endpoint: no storage, and that is not an error.
	got, err := storageConfig(base)
	if err != nil || got.pages != nil || got.artifacts != nil || got.artifactMax != 1<<30 {
		t.Fatalf("no endpoint: %+v %v", got, err)
	}

	full := base
	full.s3Endpoint = "http://garage.garage.svc:3900"
	full.s3AccessKey, full.s3SecretKey = "GKabc", "secret"
	full.pagesBaseURL = "https://pages.tail1234.ts.net"
	full.artifactMax = "1048576"
	got, err = storageConfig(full)
	if err != nil || got.pages == nil || got.artifacts == nil || got.artifactMax != 1<<20 {
		t.Fatalf("full: %+v %v", got, err)
	}

	bad := map[string]func(c *config){
		"AP_S3_ACCESS_KEY":       func(c *config) { c.s3AccessKey = "" },
		"AP_S3_SECRET_KEY":       func(c *config) { c.s3SecretKey = "" },
		"AP_PAGES_BASE_URL":      func(c *config) { c.pagesBaseURL = "" },
		"AP_PAGES_BASE_URL ":     func(c *config) { c.pagesBaseURL = "pages.example" },
		"AP_S3_ENDPOINT":         func(c *config) { c.s3Endpoint = "garage:3900" },
		"AP_ARTIFACT_MAX_BYTES":  func(c *config) { c.artifactMax = "1GiB" },
		"AP_ARTIFACT_MAX_BYTES ": func(c *config) { c.artifactMax = "0" },
		"AP_S3_PAGES_BUCKET":     func(c *config) { c.artifactsBucket = "pages" },
	}
	for want, mutate := range bad {
		c := full
		mutate(&c)
		if _, err := storageConfig(c); err == nil || !strings.Contains(err.Error(), strings.TrimSpace(want)) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
}
