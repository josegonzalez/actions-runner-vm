package config

import (
	"strconv"
	"strings"
	"testing"
)

func TestPricePerMinute(t *testing.T) {
	for _, format := range []struct{ name, set, end string }{{"yaml", ": ", "\n"}, {"toml", " = ", "\n"}} {
		for value, ok := range map[string]bool{
			"0": true, "0.006": true, "1": true, "1000000": true, "-1": false, "-0.001": false, "1000001": false,
			".nan": false, ".inf": false, "-.inf": false, "nan": false, "inf": false,
		} {
			if format.name == "toml" && strings.HasPrefix(strings.TrimPrefix(value, "-"), ".") || format.name == "yaml" && strings.HasSuffix(value, "n") && value[0] == 'n' || format.name == "yaml" && value == "inf" {
				continue // Not a number in this format
			}
			pool := `
github:
  app_id: 1
  installation_id: 1
  private_key_path: /key.pem
  scope: {type: organization, name: o}
backends: [{name: b, type: orbstack}]
pools:
  - name: linux
    backend: b
    labels: [linux]
    instance: {image: ubuntu}
    price_per_minute: ` + value
			if format.name == "toml" {
				pool = `
[github]
app_id = 1
installation_id = 1
private_key_path = "/key.pem"
scope = {type = "organization", name = "o"}
[[backends]]
name = "b"
type = "orbstack"
[[pools]]
name = "linux"
backend = "b"
labels = ["linux"]
instance = {image = "ubuntu"}
price_per_minute = ` + value
			}
			cfg, err := Parse([]byte(pool), format.name)
			if err == nil {
				err = cfg.Validate()
			}
			if ok != (err == nil) {
				t.Errorf("%s %s: expected ok %v, got %v", format.name, value, ok, err)
			}
			if err != nil && !strings.Contains(err.Error(), `pool "linux" price_per_minute`) && !strings.Contains(err.Error(), "pools[0].price_per_minute") {
				t.Errorf("%s %s: expected the name of the pool, got %v", format.name, value, err)
			}
			if err == nil {
				if got := cfg.Pools[0].PricePerMinute; got == nil || strconv.FormatFloat(*got, 'f', -1, 64) != value {
					t.Errorf("%s %s: got another price: %v", format.name, value, got)
				}
			}
		}
	}
}

func TestPricePerMinute_Messages(t *testing.T) {
	for value, message := range map[string]string{
		"-0.5": "must not be negative", ".nan": "must be a number", "2026-12-26": "must be a number", "text": "must be a number", "true": "must be a number",
		".inf": "the number is too large or too small", "1e300": "the number is too large or too small",
	} {
		checkProblems(t, "pools: [{price_per_minute: "+value+"}]\n", "yaml", "pools[0].price_per_minute: "+message)
	}
}
