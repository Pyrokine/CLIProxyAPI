package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"
)

const (
	// RedactedConfigValuePrefix identifies a placeholder valid only in management YAML edits.
	RedactedConfigValuePrefix = "__CLI_PROXY_CONFIG_SECRET_"
	// RedactedConfigAnchorPrefix identifies a redacted anchor name in management YAML edits.
	RedactedConfigAnchorPrefix = "cpa_config_anchor_"
	MaxRemoteConfigBytes       = 10 << 20
)

var storedBcryptSecret = regexp.MustCompile(`^\$2[aby]\$[0-9]{2}\$[./A-Za-z0-9]{53}$`)

var (
	errManagementSecretYAMLAlias   = errors.New("remote-management.secret-key cannot use YAML aliases or merge keys")
	errInvalidManagementSecretHash = errors.New("remote-management.secret-key has an invalid bcrypt hash")
	ErrRepeatedManagementSecret    = errors.New("management secret also appears outside remote-management.secret-key")
)

func looksLikeBcrypt(s string) bool {
	return len(s) >= 4 && (s[:4] == "$2a$" || s[:4] == "$2b$" || s[:4] == "$2y$")
}

func normalizeManagementSecret(secret string) (string, error) {
	if secret == "" {
		return "", nil
	}
	if looksLikeBcrypt(secret) {
		if _, err := bcrypt.Cost([]byte(secret)); err != nil || !storedBcryptSecret.MatchString(secret) {
			return "", errInvalidManagementSecretHash
		}
		return secret, nil
	}
	hashed, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("remote-management.secret-key: %w", err)
	}
	return string(hashed), nil
}

// PrepareRemoteConfig validates one flat YAML document and returns the exact bytes safe to publish.
func PrepareRemoteConfig(data []byte, optional bool) ([]byte, *Config, error) {
	if len(data) > MaxRemoteConfigBytes {
		return nil, nil, errors.New("remote config exceeds 10 MiB")
	}
	if !validYAMLUTF8(data) {
		return nil, nil, errors.New("remote config must use UTF-8 without NUL bytes")
	}
	if bytes.Contains(data, []byte(RedactedConfigValuePrefix)) || bytes.Contains(
		data, []byte(RedactedConfigAnchorPrefix),
	) {
		return nil, nil, errors.New("remote config contains an unresolved redaction placeholder")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		if optional && err == io.EOF {
			return data, &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}, nil
		}
		return nil, nil, errors.New("remote config must be valid YAML")
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode ||
		decoder.Decode(new(yaml.Node)) != io.EOF {
		return nil, nil, errors.New("remote config must contain one flat YAML document")
	}
	root := document.Content[0]
	if containsRedactedRemoteConfigNode(root) {
		return nil, nil, errors.New("remote config contains an unresolved redaction placeholder")
	}
	if marker, _, err := configYAMLEffectiveMappingValue(root, "config-version", nil); err != nil || marker != nil {
		return nil, nil, errors.New("remote config requires flat YAML without config-version")
	}
	if err := validateManagementSecretYAML(data); err != nil {
		return nil, nil, err
	}
	management := yamlMappingValue(root, "remote-management")
	secret := yamlMappingValue(management, "secret-key")
	if secret != nil &&
		(secret.Kind != yaml.ScalarNode || secret.Tag != "!!str" && secret.Tag != "!!null" || secret.Anchor != "") {
		return nil, nil, errors.New("remote-management.secret-key must be a string without an anchor")
	}
	cfg, err := ParseConfigBytes(data)
	if errors.Is(err, errInvalidManagementSecretHash) {
		return nil, nil, errInvalidManagementSecretHash
	}
	if err != nil {
		return nil, nil, errors.New("remote config failed validation")
	}
	if cfg.RemoteManagement.SecretKey == "" {
		return data, cfg, nil
	}
	if secret == nil || secret.Tag != "!!str" {
		return nil, nil, errors.New("remote-management.secret-key could not be located")
	}
	if looksLikeBcrypt(secret.Value) {
		return data, cfg, nil
	}
	if err := CheckManagementSecretCopies(&document, secret); err != nil {
		return nil, nil, err
	}
	secret.Value = cfg.RemoteManagement.SecretKey
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(&document); err != nil {
		return nil, nil, errors.New("failed to encode protected remote config")
	}
	if err := encoder.Close(); err != nil {
		return nil, nil, errors.New("failed to finish protected remote config")
	}
	encoded := PreserveConfigYAMLBOM(data, output.Bytes())
	if len(encoded) > MaxRemoteConfigBytes {
		return nil, nil, errors.New("protected remote config exceeds 10 MiB")
	}
	return encoded, cfg, nil
}

func containsRedactedRemoteConfigNode(node *yaml.Node) bool {
	if strings.Contains(node.Value, RedactedConfigValuePrefix) || strings.HasPrefix(
		node.Anchor, RedactedConfigAnchorPrefix,
	) {
		return true
	}
	return slices.ContainsFunc(node.Content, containsRedactedRemoteConfigNode)
}

// CheckManagementSecretCopies rejects plaintext that would remain after rewriting the management key.
func CheckManagementSecretCopies(document, secret *yaml.Node) error {
	if secret.Kind == yaml.ScalarNode && secret.Tag == "!!str" && secret.Value != "" &&
		!looksLikeBcrypt(secret.Value) &&
		containsRemoteConfigSecret(document, secret, secret.Value, reflect.TypeFor[Config]()) {
		return ErrRepeatedManagementSecret
	}
	return nil
}

func containsRemoteConfigSecret(node, secret *yaml.Node, plain string, typ reflect.Type) bool {
	if len(plain) >= 6 && strings.Contains(node.HeadComment+node.LineComment+node.FootComment+node.Anchor, plain) {
		return true
	}
	if node != secret && (node.Value == plain || len(plain) >= 6 && strings.Contains(node.Value, plain)) {
		return true
	}
	for typ != nil && (typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array) {
		typ = typ.Elem()
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			field := configYAMLFieldType(typ, key.Value)
			// 只排除结构体声明的固定键名，动态键、注释和锚点仍检查明文副本
			if field != nil && typ.Kind() == reflect.Struct && key.Kind == yaml.ScalarNode {
				copyKey := *key
				copyKey.Value = ""
				key = &copyKey
			}
			if containsRemoteConfigSecret(key, secret, plain, nil) ||
				containsRemoteConfigSecret(value, secret, plain, field) {
				return true
			}
		}
		return false
	}
	for _, child := range node.Content {
		if containsRemoteConfigSecret(child, secret, plain, typ) {
			return true
		}
	}
	return false
}

func validateManagementSecretYAML(data []byte) error {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) == 0 || document.Content[0] == nil {
		return nil
	}
	remoteManagement, merged, errLookup := configYAMLEffectiveMappingValue(
		document.Content[0],
		"remote-management",
		nil,
	)
	if errLookup != nil {
		return errLookup
	}
	if remoteManagement == nil {
		return nil
	}
	if merged || remoteManagement.Kind == yaml.AliasNode {
		return errManagementSecretYAMLAlias
	}
	secret, merged, errLookup := configYAMLEffectiveMappingValue(
		remoteManagement,
		"secret-key",
		nil,
	)
	if errLookup != nil {
		return errLookup
	}
	if secret != nil && (merged || secret.Kind == yaml.AliasNode) {
		return errManagementSecretYAMLAlias
	}
	return nil
}

// YAMLEffectiveMappingValue resolves a key and reports whether it came through an alias or merge.
func YAMLEffectiveMappingValue(mapping *yaml.Node, key string) (*yaml.Node, bool, error) {
	return configYAMLEffectiveMappingValue(mapping, key, nil)
}

func configYAMLEffectiveMappingValue(
	mapping *yaml.Node,
	key string,
	seen map[*yaml.Node]struct{},
) (*yaml.Node, bool, error) {
	if mapping == nil {
		return nil, false, nil
	}
	if seen == nil {
		seen = make(map[*yaml.Node]struct{})
	}
	if _, duplicate := seen[mapping]; duplicate {
		return nil, false, fmt.Errorf("config YAML contains a cyclic alias")
	}
	seen[mapping] = struct{}{}
	defer delete(seen, mapping)

	if mapping.Kind == yaml.AliasNode {
		if mapping.Alias == nil {
			return nil, false, fmt.Errorf("config YAML contains an unresolved alias")
		}
		value, _, errLookup := configYAMLEffectiveMappingValue(mapping.Alias, key, seen)
		return value, true, errLookup
	}
	if mapping.Kind != yaml.MappingNode {
		return nil, false, nil
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		keyValue, aliased, errKey := configYAMLScalarValue(mapping.Content[index], nil)
		if errKey != nil {
			return nil, false, errKey
		}
		if keyValue == key && keyValue != "<<" {
			return mapping.Content[index+1], aliased, nil
		}
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		keyValue, _, errKey := configYAMLScalarValue(mapping.Content[index], nil)
		if errKey != nil {
			return nil, false, errKey
		}
		if keyValue != "<<" {
			continue
		}
		value, found, errLookup := configYAMLMergedMappingValue(mapping.Content[index+1], key, seen)
		if errLookup != nil {
			return nil, false, errLookup
		}
		if found {
			return value, true, nil
		}
	}
	return nil, false, nil
}

func configYAMLScalarValue(
	node *yaml.Node,
	seen map[*yaml.Node]struct{},
) (string, bool, error) {
	if node == nil {
		return "", false, nil
	}
	if seen == nil {
		seen = make(map[*yaml.Node]struct{})
	}
	if _, duplicate := seen[node]; duplicate {
		return "", false, fmt.Errorf("config YAML contains a cyclic alias")
	}
	seen[node] = struct{}{}
	defer delete(seen, node)
	if node.Kind == yaml.AliasNode {
		if node.Alias == nil {
			return "", false, fmt.Errorf("config YAML contains an unresolved alias")
		}
		value, _, errResolve := configYAMLScalarValue(node.Alias, seen)
		return value, true, errResolve
	}
	if node.Kind != yaml.ScalarNode {
		return "", false, nil
	}
	return node.Value, false, nil
}

func configYAMLMergedMappingValue(
	node *yaml.Node,
	key string,
	seen map[*yaml.Node]struct{},
) (*yaml.Node, bool, error) {
	if node == nil {
		return nil, false, nil
	}
	if node.Kind == yaml.SequenceNode {
		for _, child := range node.Content {
			value, _, errLookup := configYAMLEffectiveMappingValue(child, key, seen)
			if errLookup != nil {
				return nil, false, errLookup
			}
			if value != nil {
				return value, true, nil
			}
		}
		return nil, false, nil
	}
	value, _, errLookup := configYAMLEffectiveMappingValue(node, key, seen)
	return value, value != nil, errLookup
}
