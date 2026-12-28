package server

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
	"net/http"

	"mike/pkg/logging"
)

const pwaManifestLimit = 1 << 20

// handlePWAManifest serves the built manifest with the server-wide display name applied. The route is
// public because browser installation fetches it without a session.
func (s *Server) handlePWAManifest(w http.ResponseWriter, r *http.Request) {
	body, err := readPWAManifest(s.assets)
	if err != nil {
		Fault(w, "read PWA manifest", err)
		return
	}
	name, err := s.configStore.PWAName()
	if err != nil {
		Fault(w, "read PWA name", err)
		return
	}
	if name != "" {
		var manifest map[string]any
		if err := json.Unmarshal(body, &manifest); err != nil {
			Fault(w, "decode PWA manifest", err)
			return
		}
		if manifest == nil {
			Fault(w, "decode PWA manifest", fmt.Errorf("manifest.webmanifest is not a JSON object"))
			return
		}
		manifest["name"] = name
		manifest["short_name"] = name
		body, err = json.Marshal(manifest)
		if err != nil {
			Fault(w, "encode PWA manifest", err)
			return
		}
	}

	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		logging.For(logging.HTTP).Warnf("PWA: failed to serve manifest: %v", err)
	}
}

func readPWAManifest(assets fs.FS) ([]byte, error) {
	f, err := assets.Open("manifest.webmanifest")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, pwaManifestLimit+1))
	if err != nil {
		return nil, err
	}
	if len(body) > pwaManifestLimit {
		return nil, fmt.Errorf("manifest.webmanifest exceeds %d bytes", pwaManifestLimit)
	}
	return body, nil
}
