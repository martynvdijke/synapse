package authelia

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/argon2"
	"gopkg.in/yaml.v3"
)

// ErrUserExists is returned when adding a user whose name is already present
// in the Authelia users database.
var ErrUserExists = errors.New("user already exists in Authelia users database")

// PasswordPolicy mirrors Authelia's authentication_backend.file.password block.
type PasswordPolicy struct {
	Algorithm   string `yaml:"algorithm"`
	Iterations  uint32 `yaml:"iterations"`
	SaltLength  uint32 `yaml:"salt_length"`
	Parallelism uint8  `yaml:"parallelism"`
	Memory      uint32 `yaml:"memory"`
	KeyLength   uint32 `yaml:"key_length"`
}

type autheliaAuthSettings struct {
	AuthenticationBackend struct {
		File struct {
			Path     string         `yaml:"path"`
			Password PasswordPolicy `yaml:"password"`
		} `yaml:"file"`
	} `yaml:"authentication_backend"`
}

// AutheliaUser describes one entry in Authelia's users_database.yml.
type AutheliaUser struct {
	Username    string
	Password    string
	DisplayName string
	Email       string
	Groups      []string
	Disabled    bool
}

func loadAuthSettings(configPath string) (autheliaAuthSettings, error) {
	var settings autheliaAuthSettings
	data, err := os.ReadFile(configPath)
	if err != nil {
		return settings, fmt.Errorf("read authelia config: %w", err)
	}
	if err := yaml.Unmarshal(data, &settings); err != nil {
		return settings, fmt.Errorf("parse authelia config: %w", err)
	}
	return settings, nil
}

// ResolveUsersPath returns the writable path to Authelia's users database.
// The configured path is written for the Authelia container's filesystem, so
// when this process cannot see it directly we also try the same basename next
// to configuration.yml (the common bind-mount layout).
func ResolveUsersPath(configPath string) (string, error) {
	settings, err := loadAuthSettings(configPath)
	if err != nil {
		return "", err
	}
	configured := strings.TrimSpace(settings.AuthenticationBackend.File.Path)
	if configured == "" {
		return "", fmt.Errorf("authelia config has no authentication_backend.file.path")
	}
	candidates := []string{configured}
	sibling := filepath.Join(filepath.Dir(configPath), filepath.Base(configured))
	if sibling != configured {
		candidates = append(candidates, sibling)
	}
	for _, candidate := range candidates {
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("authelia users database not found (tried %s)", strings.Join(candidates, ", "))
}

// LoadPasswordPolicy reads the password hashing policy from configuration.yml.
func LoadPasswordPolicy(configPath string) (PasswordPolicy, error) {
	settings, err := loadAuthSettings(configPath)
	if err != nil {
		return PasswordPolicy{}, err
	}
	return settings.AuthenticationBackend.File.Password, nil
}

func normalizedPolicy(p PasswordPolicy) (PasswordPolicy, error) {
	if p.Algorithm == "" {
		p.Algorithm = "argon2id"
	}
	if strings.ToLower(p.Algorithm) != "argon2id" {
		return p, fmt.Errorf("unsupported Authelia password algorithm %q (only argon2id is supported)", p.Algorithm)
	}
	if p.Iterations == 0 {
		p.Iterations = 1
	}
	if p.SaltLength == 0 {
		p.SaltLength = 16
	}
	if p.Parallelism == 0 {
		p.Parallelism = 8
	}
	if p.Memory == 0 {
		p.Memory = 64
	}
	if p.KeyLength == 0 {
		p.KeyLength = 32
	}
	return p, nil
}

// HashPassword creates an Authelia-compatible argon2id password hash. Authelia
// expresses memory in KiB units multiplied by 1024 in the encoded hash.
func HashPassword(password string, policy PasswordPolicy) (string, error) {
	p, err := normalizedPolicy(policy)
	if err != nil {
		return "", err
	}
	salt := make([]byte, p.SaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	memoryKiB := p.Memory * 1024
	hash := argon2.IDKey([]byte(password), salt, p.Iterations, memoryKiB, p.Parallelism, p.KeyLength)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, memoryKiB, p.Iterations, p.Parallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

// AddUser inserts a new user into Authelia's users_database.yml, preserving
// all other users and fields. It returns ErrUserExists if the username is
// already present.
func AddUser(configPath string, user AutheliaUser) error {
	if strings.TrimSpace(user.Username) == "" {
		return errors.New("username is required")
	}
	if user.Password == "" {
		return errors.New("password hash is required")
	}
	usersPath, err := ResolveUsersPath(configPath)
	if err != nil {
		return err
	}
	return upsertUserNode(usersPath, user, false)
}

// HashPasswordForConfig reads the configured password policy and hashes pw.
func HashPasswordForConfig(configPath, pw string) (string, error) {
	policy, err := LoadPasswordPolicy(configPath)
	if err != nil {
		return "", err
	}
	return HashPassword(pw, policy)
}

// CreateAutheliaUser hashes a plaintext password using the instance's policy
// and inserts the user into Authelia's users database.
func CreateAutheliaUser(configPath string, user AutheliaUser, plainPassword string) (AutheliaUser, error) {
	hash, err := HashPasswordForConfig(configPath, plainPassword)
	if err != nil {
		return user, err
	}
	user.Password = hash
	if user.DisplayName == "" {
		user.DisplayName = user.Username
	}
	if user.Groups == nil {
		user.Groups = []string{}
	}
	if err := AddUser(configPath, user); err != nil {
		return user, err
	}
	return user, nil
}

// UserExists reports whether username exists in the instance's users database.
func UserExists(configPath, username string) (bool, error) {
	usersPath, err := ResolveUsersPath(configPath)
	if err != nil {
		return false, err
	}
	root, err := loadYAMLMapping(usersPath)
	if err != nil {
		return false, err
	}
	users := findMappingValue(root, "users")
	if users == nil || users.Kind != yaml.MappingNode {
		return false, nil
	}
	return findMappingValue(users, username) != nil, nil
}

// ListUsers returns the usernames present in Authelia's users database.
func ListUsers(configPath string) ([]string, error) {
	usersPath, err := ResolveUsersPath(configPath)
	if err != nil {
		return nil, err
	}
	root, err := loadYAMLMapping(usersPath)
	if err != nil {
		return nil, err
	}
	users := findMappingValue(root, "users")
	if users == nil || users.Kind != yaml.MappingNode {
		return []string{}, nil
	}
	names := make([]string, 0, len(users.Content)/2)
	for i := 0; i+1 < len(users.Content); i += 2 {
		names = append(names, users.Content[i].Value)
	}
	return names, nil
}

func loadYAMLMapping(path string) (*yaml.Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read yaml: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("invalid YAML document: expected top-level mapping")
	}
	return doc.Content[0], nil
}

func saveYAMLMapping(path string, root *yaml.Node) error {
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return fmt.Errorf("marshal yaml: %w", err)
	}
	mode := os.FileMode(0644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.WriteFile(path, out, mode); err != nil {
		return fmt.Errorf("write yaml: %w", err)
	}
	return nil
}

func upsertUserNode(usersPath string, user AutheliaUser, overwrite bool) error {
	root, err := loadYAMLMapping(usersPath)
	if err != nil {
		return err
	}
	users := findMappingValue(root, "users")
	if users == nil {
		users = &yaml.Node{Kind: yaml.MappingNode}
		setOrAddMappingKey(root, "users", users)
	}
	if users.Kind != yaml.MappingNode {
		return errors.New("invalid users database: users is not a mapping")
	}
	existing := findMappingValue(users, user.Username)
	if existing != nil && !overwrite {
		return ErrUserExists
	}

	entry := map[string]any{
		"password":    user.Password,
		"displayname": firstNonEmpty(user.DisplayName, user.Username),
		"email":       user.Email,
		"groups":      nonNilStrings(user.Groups),
		"disabled":    user.Disabled,
	}
	entryBytes, err := yaml.Marshal(entry)
	if err != nil {
		return fmt.Errorf("encode user entry: %w", err)
	}
	var entryDoc yaml.Node
	if err := yaml.Unmarshal(entryBytes, &entryDoc); err != nil {
		return fmt.Errorf("encode user entry node: %w", err)
	}
	if entryDoc.Kind != yaml.DocumentNode || len(entryDoc.Content) == 0 {
		return errors.New("encode user entry: empty document")
	}
	valueNode := entryDoc.Content[0]
	if existing != nil {
		// Preserve unknown per-user fields while replacing core account fields.
		if existing.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(valueNode.Content); i += 2 {
				setOrAddMappingKey(existing, valueNode.Content[i].Value, valueNode.Content[i+1])
			}
		} else {
			// Replace malformed scalar entry in place.
			for i := 0; i+1 < len(users.Content); i += 2 {
				if users.Content[i].Value == user.Username {
					users.Content[i+1] = valueNode
					break
				}
			}
		}
	} else {
		users.Content = append(users.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: user.Username},
			valueNode,
		)
	}
	return saveYAMLMapping(usersPath, root)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
