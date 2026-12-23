package dashboard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"strings"
	"testing"
)

type vendorManifest struct {
	Dependencies []struct {
		Name     string `json:"name"`
		Registry string `json:"registry"`
		Version  string `json:"version"`
		URL      string `json:"url"`
		SHA256   string `json:"sha256"`
		License  string `json:"license"`
		Files    []struct {
			To     string `json:"to"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	} `json:"dependencies"`
}

// TestVendorManifest checks every vendored file against vendor.json, and
// that every file under static/vendor/ is listed there with a license next
// to it, so nothing is vendored without a version, checksum and license.
func TestVendorManifest(t *testing.T) {
	b, err := os.ReadFile("vendor.json")
	if err != nil {
		t.Fatal(err)
	}
	var m vendorManifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, d := range m.Dependencies {
		if d.Name == "" || d.Version == "" || d.URL == "" || len(d.SHA256) != 64 || d.License == "" || len(d.Files) == 0 {
			t.Errorf("%s: incomplete entry", d.Name)
		}
		if d.Registry == "npm" && !strings.HasPrefix(d.URL, "https://registry.npmjs.org/") {
			t.Errorf("%s: url %s", d.Name, d.URL)
		}
		hasLicense := d.Registry == "local"
		for _, f := range d.Files {
			data, err := os.ReadFile(f.To)
			if err != nil {
				t.Errorf("%s: %v", d.Name, err)
				continue
			}
			h := sha256.Sum256(data)
			if got := hex.EncodeToString(h[:]); got != f.SHA256 {
				t.Errorf("%s: %s has sha256 %s, vendor.json says %s; copy it again, or update vendor.json if you changed it on purpose", d.Name, f.To, got, f.SHA256)
			}
			listed[f.To] = true
			if strings.HasPrefix(f.To[strings.LastIndex(f.To, "/")+1:], "LICENSE") {
				hasLicense = true
			}
		}
		if !hasLicense {
			t.Errorf("%s: no license file", d.Name)
		}
	}
	err = fs.WalkDir(os.DirFS("."), "static/vendor", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !listed[p] {
			t.Errorf("%s isn't listed in vendor.json", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
