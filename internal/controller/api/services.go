package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"sync"
)

// notReadyServices is the exact body served while no valid services file is
// loaded: never an empty services{} that a host could mirror as "no services".
const notReadyServices = `{"schema":"fleet.services.v1","generated_at":null,"services":null}`

// ServicesFile holds the committed services/fleet-services.json, loaded at
// start and on SIGHUP. Current is safe for concurrent use.
type ServicesFile struct {
	path string

	mu          sync.RWMutex
	body        []byte
	generatedAt string
	ok          bool
}

// NewServicesFile returns a ServicesFile for path after one initial Reload;
// the error of that load is ignored (an absent file means "not ok").
func NewServicesFile(path string) *ServicesFile {
	f := &ServicesFile{path: path}
	_ = f.Reload()
	return f
}

// Reload re-reads the file. When the file is absent, unreadable, or not a JSON
// object with "schema":"fleet.services.v1", the state becomes not ok (the
// endpoint answers 503) and the error is returned.
func (f *ServicesFile) Reload() error {
	if f == nil {
		return errors.New("services: nil file")
	}
	body, gen, err := loadServices(f.path)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err != nil {
		f.body, f.generatedAt, f.ok = nil, "", false
		return err
	}
	f.body, f.generatedAt, f.ok = body, gen, true
	return nil
}

func loadServices(path string) ([]byte, string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil || top == nil {
		return nil, "", errors.New("services: file is not a JSON object")
	}
	var schema string
	if raw, ok := top["schema"]; !ok || json.Unmarshal(raw, &schema) != nil || schema != "fleet.services.v1" {
		return nil, "", errors.New("services: schema must be fleet.services.v1")
	}
	var gen string
	if raw, ok := top["generated_at"]; ok {
		_ = json.Unmarshal(raw, &gen) // null or a non-string reads as ""
	}
	return bytes.Clone(b), gen, nil
}

// Current returns the file bytes verbatim, its generated_at and whether a
// valid document is loaded.
func (f *ServicesFile) Current() (body []byte, generatedAt string, ok bool) {
	if f == nil {
		return nil, "", false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.ok {
		return nil, "", false
	}
	return bytes.Clone(f.body), f.generatedAt, true
}
