package config

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"mike/backend/types"
)

// configUpdates is the decoded body of PUT /api/config. A field stays encoded, so "was this key sent"
// and "what type was sent" stay answerable and a type mismatch becomes a 400.
//
// A JSON null reads as absent, so a client sending "providers": null keeps the provider list.
type configUpdates struct {
	fields map[string]jsontext.Value
	// err is reported as a 400. Recording it, instead of returning it, keeps the handler a linear list
	// of assignments.
	err error
}

func newConfigUpdates(body []byte) (*configUpdates, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	return &configUpdates{fields: fields}, nil
}

// field reports whether key was sent. Absent and null both mean "not sent"; anything else that does not
// decode is recorded as this request's error.
func (u *configUpdates) field(key string, target any) bool {
	raw, ok := u.fields[key]
	if !ok || string(raw) == "null" {
		return false
	}
	if err := json.Unmarshal(raw, target); err != nil {
		u.note(key)
		return false
	}
	return true
}

// note records the first bad field. The raw JSON error is not repeated back.
func (u *configUpdates) note(key string) {
	if u.err == nil {
		u.err = fmt.Errorf("invalid value for %s", key)
	}
}

func (u *configUpdates) strOr(key, cur string) string {
	var v string
	if u.field(key, &v) {
		return v
	}
	return cur
}

// ptrOr keeps the answer a pointer, so a stored "no opinion" survives a save that never mentions the
// field: cur comes back when the payload sent nothing for the key.
func (u *configUpdates) ptrOr[T any](key string, cur *T) *T {
	var v T
	if u.field(key, &v) {
		return &v
	}
	return cur
}

// modeOr refuses a mode it does not recognise, so neither the UI echo nor a task run carries one. A row
// read from the database is coerced instead; see `GetConfig()`.
func (u *configUpdates) modeOr(key string, cur *types.OperatingMode) *types.OperatingMode {
	var s string
	if !u.field(key, &s) {
		return cur
	}
	mode, valid := types.ParseOperatingMode(s)
	if !valid {
		u.note(key)
		return cur
	}
	return &mode
}

// operatingModePtr renders a stored mode as the string the wire carries.
func operatingModePtr(m *types.OperatingMode) *string {
	if m == nil {
		return nil
	}
	s := string(*m)
	return &s
}
