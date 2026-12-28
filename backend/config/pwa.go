package config

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const pwaNameMaxRunes = 100

// normalizePWAName keeps the manifest name to one bounded line. Blank restores the manifest's default.
func normalizePWAName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", nil
	}
	if !utf8.ValidString(name) {
		return "", fmt.Errorf("%w: pwa_name must be valid UTF-8", ErrInvalidConfig)
	}
	if utf8.RuneCountInString(name) > pwaNameMaxRunes {
		return "", fmt.Errorf("%w: pwa_name must be at most %d characters", ErrInvalidConfig, pwaNameMaxRunes)
	}
	if strings.IndexFunc(name, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	}) >= 0 {
		return "", fmt.Errorf("%w: pwa_name contains a control or line-break character", ErrInvalidConfig)
	}
	return name, nil
}

// PWAName returns the server-wide manifest name. An invalid hand-edited row falls back to the default;
// a snapshot failure is returned so the manifest is not silently answered with the wrong name.
func (cs *ConfigStore) PWAName() (string, error) {
	snap, err := cs.snapshot()
	if err != nil {
		return "", err
	}
	name, err := normalizePWAName(snap.rows[prefPWAName.key])
	if err != nil {
		return "", nil
	}
	return name, nil
}
