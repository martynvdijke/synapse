package authelia

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const whitelistFixture = `server:
  address: 'tcp://:9091'

definitions:
  network:
    internal:
      - 127.0.0.1/32
      - 172.20.0.0/24
    other:
      - 10.0.0.0/8

access_control:
  default_policy: deny
  rules:
    - domain: "*.example.com"
      networks:
        - internal
      policy: bypass
    - domain: app.example.com
      policy: one_factor
`

func writeWhitelistConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "configuration.yml")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestWhitelist_AddListRemovePreservesConfig(t *testing.T) {
	path := writeWhitelistConfig(t, whitelistFixture)

	added, err := AddWhitelistIP(path, "192.168.1.50")
	if err != nil || !added {
		t.Fatalf("AddWhitelistIP: added=%v err=%v", added, err)
	}
	added, err = AddWhitelistIP(path, "192.168.1.50")
	if err != nil || added {
		t.Fatalf("duplicate AddWhitelistIP: added=%v err=%v", added, err)
	}
	// CIDR normalization: host bits are masked to the network address.
	added, err = AddWhitelistIP(path, "10.1.2.3/24")
	if err != nil || !added {
		t.Fatalf("AddWhitelistIP CIDR: added=%v err=%v", added, err)
	}
	if _, err := AddWhitelistIP(path, "not-an-ip"); err == nil {
		t.Fatal("invalid IP accepted")
	}

	entries, err := ListWhitelistIPs(path)
	if err != nil {
		t.Fatalf("ListWhitelistIPs: %v", err)
	}
	joined := strings.Join(entries, ",")
	for _, want := range []string{"127.0.0.1/32", "172.20.0.0/24", "192.168.1.50", "10.1.2.0/24"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("entries %v missing %s", entries, want)
		}
	}

	// Existing unrelated sections and rules must survive.
	data, _ := os.ReadFile(path)
	text := string(data)
	if !strings.HasPrefix(text, "server:") || !strings.Contains(text, "other:") || !strings.Contains(text, "app.example.com") {
		t.Fatalf("unrelated config data lost:\n%s", text)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("config is no longer valid yaml: %v", err)
	}

	removed, err := RemoveWhitelistIP(path, "192.168.1.50")
	if err != nil || !removed {
		t.Fatalf("RemoveWhitelistIP: removed=%v err=%v", removed, err)
	}
	removed, err = RemoveWhitelistIP(path, "192.168.1.50")
	if err != nil || removed {
		t.Fatalf("second RemoveWhitelistIP: removed=%v err=%v", removed, err)
	}
	entries, _ = ListWhitelistIPs(path)
	joined = strings.Join(entries, ",")
	if strings.Contains(joined, "192.168.1.50") {
		t.Fatalf("IP still present after remove: %v", entries)
	}
}

func TestWhitelist_CreatesMissingDefinitions(t *testing.T) {
	path := writeWhitelistConfig(t, "access_control:\n  default_policy: deny\n  rules: []\n")
	added, err := AddWhitelistIP(path, "203.0.113.7")
	if err != nil || !added {
		t.Fatalf("AddWhitelistIP: added=%v err=%v", added, err)
	}
	entries, err := ListWhitelistIPs(path)
	if err != nil || len(entries) != 1 || entries[0] != "203.0.113.7" {
		t.Fatalf("ListWhitelistIPs = %v, %v", entries, err)
	}
	// access_control remains parseable.
	if _, err := ParseConfig(path); err != nil {
		t.Fatalf("ParseConfig after add: %v", err)
	}
}
