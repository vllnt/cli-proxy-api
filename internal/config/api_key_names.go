package config

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxAPIKeyNameLength caps a display name, in characters.
const MaxAPIKeyNameLength = 64

// apiKeyNameIDPattern is the usage-stats key id: "key-" plus the first 8 hex digits of the key's sha256.
var apiKeyNameIDPattern = regexp.MustCompile(`^key-[0-9a-f]{8}$`)

// ValidateAPIKeyNames checks access.api-key-names. Names are display only: they never change
// which credentials a key may use (that is access.api-key-labels). An id whose key is no longer
// in access.api-keys is accepted and ignored, so removing a key never breaks the config.
func (c *SDKConfig) ValidateAPIKeyNames() error {
	if c == nil {
		return nil
	}
	for _, id := range sortedKeys(c.APIKeyNames) {
		if !apiKeyNameIDPattern.MatchString(id) {
			// Never echo the entry: a pasted key value must not reach errors or logs.
			return fmt.Errorf("access.api-key-names: an entry (%d characters) is not a key id (key- plus 8 lowercase hex digits)", len(id))
		}
		name := c.APIKeyNames[id]
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("access.api-key-names.%s: name must not be empty", id)
		}
		if name != strings.TrimSpace(name) {
			return fmt.Errorf("access.api-key-names.%s: name must not have leading or trailing whitespace", id)
		}
		if utf8.RuneCountInString(name) > MaxAPIKeyNameLength {
			return fmt.Errorf("access.api-key-names.%s: name is longer than %d characters", id, MaxAPIKeyNameLength)
		}
		if strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return fmt.Errorf("access.api-key-names.%s: name must not contain control characters", id)
		}
	}
	return nil
}
