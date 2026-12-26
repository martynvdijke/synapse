package authelia

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"gopkg.in/yaml.v3"
)

// normalizeNetwork validates an IP address or CIDR and returns a canonical
// representation suitable for Authelia's definitions.network lists.
func normalizeNetwork(input string) (string, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", errors.New("IP address is required")
	}
	if strings.Contains(s, "/") {
		_, ipnet, err := net.ParseCIDR(s)
		if err != nil {
			return "", fmt.Errorf("invalid CIDR %q: %w", input, err)
		}
		return ipnet.String(), nil
	}
	ip := net.ParseIP(s)
	if ip == nil {
		return "", fmt.Errorf("invalid IP address %q", input)
	}
	return ip.String(), nil
}

func sameNetwork(a, b string) bool {
	na, errA := normalizeNetwork(a)
	nb, errB := normalizeNetwork(b)
	if errA == nil && errB == nil {
		return na == nb
	}
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}

// ensureInternalNetworksNode returns the sequence node at
// definitions.network.internal, creating missing parents.
func ensureInternalNetworksNode(root *yaml.Node) (*yaml.Node, error) {
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("invalid YAML root")
	}
	defs := findMappingValue(root, "definitions")
	if defs == nil {
		defs = &yaml.Node{Kind: yaml.MappingNode}
		setOrAddMappingKey(root, "definitions", defs)
	}
	if defs.Kind != yaml.MappingNode {
		return nil, errors.New("invalid definitions: expected mapping")
	}
	network := findMappingValue(defs, "network")
	if network == nil {
		network = &yaml.Node{Kind: yaml.MappingNode}
		setOrAddMappingKey(defs, "network", network)
	}
	if network.Kind != yaml.MappingNode {
		return nil, errors.New("invalid definitions.network: expected mapping")
	}
	internal := findMappingValue(network, "internal")
	if internal == nil {
		internal = &yaml.Node{Kind: yaml.SequenceNode}
		setOrAddMappingKey(network, "internal", internal)
	}
	if internal.Kind != yaml.SequenceNode {
		return nil, errors.New("invalid definitions.network.internal: expected list")
	}
	return internal, nil
}

func findInternalNetworksNode(root *yaml.Node) (*yaml.Node, bool) {
	defs := findMappingValue(root, "definitions")
	if defs == nil || defs.Kind != yaml.MappingNode {
		return nil, false
	}
	network := findMappingValue(defs, "network")
	if network == nil || network.Kind != yaml.MappingNode {
		return nil, false
	}
	internal := findMappingValue(network, "internal")
	if internal == nil || internal.Kind != yaml.SequenceNode {
		return nil, false
	}
	return internal, true
}

func sequenceValues(seq *yaml.Node) []string {
	vals := make([]string, 0, len(seq.Content))
	for _, n := range seq.Content {
		if n.Kind == yaml.ScalarNode {
			vals = append(vals, n.Value)
		}
	}
	return vals
}

// ListWhitelistIPs returns entries from definitions.network.internal. This is
// the network group the existing bypass access_control rule trusts.
func ListWhitelistIPs(configPath string) ([]string, error) {
	root, err := loadYAMLMapping(configPath)
	if err != nil {
		return nil, err
	}
	internal, ok := findInternalNetworksNode(root)
	if !ok {
		return []string{}, nil
	}
	return sequenceValues(internal), nil
}

// NormalizeNetwork validates an IP/CIDR and returns its canonical form.
func NormalizeNetwork(input string) (string, error) {
	return normalizeNetwork(input)
}

// AddWhitelistIP adds an IP or CIDR to Authelia's internal network list. It
// returns true when a new entry was written and false when it was already
// present. All other configuration sections are preserved.
func AddWhitelistIP(configPath, ip string) (bool, error) {
	normalized, err := normalizeNetwork(ip)
	if err != nil {
		return false, err
	}
	root, err := loadYAMLMapping(configPath)
	if err != nil {
		return false, err
	}
	internal, err := ensureInternalNetworksNode(root)
	if err != nil {
		return false, err
	}
	for _, existing := range sequenceValues(internal) {
		if sameNetwork(existing, normalized) {
			return false, nil
		}
	}
	internal.Content = append(internal.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: normalized})
	if err := saveYAMLMapping(configPath, root); err != nil {
		return false, err
	}
	return true, nil
}

// RemoveWhitelistIP removes an IP or CIDR from definitions.network.internal.
// Returns true when an entry was removed.
func RemoveWhitelistIP(configPath, ip string) (bool, error) {
	root, err := loadYAMLMapping(configPath)
	if err != nil {
		return false, err
	}
	internal, ok := findInternalNetworksNode(root)
	if !ok {
		return false, nil
	}
	kept := make([]*yaml.Node, 0, len(internal.Content))
	removed := false
	for _, n := range internal.Content {
		if n.Kind == yaml.ScalarNode && sameNetwork(n.Value, ip) {
			removed = true
			continue
		}
		kept = append(kept, n)
	}
	if !removed {
		return false, nil
	}
	internal.Content = kept
	if err := saveYAMLMapping(configPath, root); err != nil {
		return false, err
	}
	return true, nil
}
