package storeconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// The per-store document is the --config file of an inventoryd that Setup
// declares for one reserved store: its folder, the folder's file identity and
// the catalogue the store holds. Its bytes stay those 0.9.0 wrote until the
// manifests service carries the catalogue.

// PinnedFile is one file of a reserved Setup store's catalogue.
type PinnedFile struct {
	// Path is slash-separated and relative to the store's root.
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Role is the file's role in the models it belongs to; it may be empty.
	Role string `json:"role,omitempty"`
}

// PinnedModel is one model of a reserved Setup store's catalogue: its name
// and the paths of the pinned files it is made of.
type PinnedModel struct {
	Name  string   `json:"name"`
	Files []string `json:"files"`
}

// SetupStoreRoot is one Setup-approved local folder of a reserved store.
type SetupStoreRoot struct {
	Store           string `json:"store"`
	Path            string `json:"path"`
	ExpectedFileKey string `json:"expected_file_key"`
	// Files are the catalogue files the store holds, with the digests Setup
	// verified when it staged them.
	Files []PinnedFile `json:"files,omitempty"`
	// Models are the catalogue's models by the files they are made of.
	Models []PinnedModel `json:"models,omitempty"`
}

// SetupStoreDocument is the per-store document: exactly one root.
type SetupStoreDocument struct {
	ExtraRoots []SetupStoreRoot `json:"extra_roots"`
}

// Encode is the document's bytes, as 0.9.0 wrote them.
func (d SetupStoreDocument) Encode() ([]byte, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode inventory setup: %w", err)
	}
	return append(data, '\n'), nil
}

// Validate refuses a document that is not one reserved store at an absolute
// folder with its file identity and a clean catalogue.
func (d SetupStoreDocument) Validate() error {
	if len(d.ExtraRoots) != 1 {
		return errors.New("invalid Setup inventory root")
	}
	root := d.ExtraRoots[0]
	if !SetupStore(root.Store) || root.Path == "" || !filepath.IsAbs(root.Path) || root.ExpectedFileKey == "" {
		return errors.New("invalid Setup inventory root")
	}
	if err := validPinnedFiles(root.Files); err != nil {
		return err
	}
	return validPinnedModels(root.Files, root.Models)
}

// validPinnedFiles refuses a pinned file that is not one clean relative path
// below the root with a size and a lowercase SHA-256, and a path named twice.
func validPinnedFiles(files []PinnedFile) error {
	seen := map[string]bool{}
	for _, f := range files {
		if f.Path == "" || path.IsAbs(f.Path) || path.Clean(f.Path) != f.Path || f.Path == ".." || strings.HasPrefix(f.Path, "../") ||
			strings.ContainsAny(f.Path, `\:`) || seen[f.Path] || f.Size < 1 || len(f.SHA256) != 64 ||
			strings.Trim(f.SHA256, "0123456789abcdef") != "" {
			return fmt.Errorf("the Setup store's pinned file %q is not one clean relative path with a size and SHA-256", f.Path)
		}
		seen[f.Path] = true
	}
	return nil
}

// validPinnedModels refuses a model with no name, a name given twice, no
// files or a file the catalogue does not pin.
func validPinnedModels(files []PinnedFile, models []PinnedModel) error {
	pinned := make(map[string]bool, len(files))
	for _, f := range files {
		pinned[f.Path] = true
	}
	seen := map[string]bool{}
	for _, m := range models {
		if strings.TrimSpace(m.Name) == "" || len(m.Name) > 256 || seen[m.Name] || len(m.Files) == 0 {
			return fmt.Errorf("the Setup store's model %q is not one named model with files", m.Name)
		}
		seen[m.Name] = true
		for _, p := range m.Files {
			if !pinned[p] {
				return fmt.Errorf("the Setup store's model %s names %q, which it does not pin", m.Name, p)
			}
		}
	}
	return nil
}

// SetupStore reports a reserved Setup store name: the catalogue store, the
// picture store or a chat store named by its folder's identity.
func SetupStore(store string) bool {
	if store == "oa-catalogue" || store == SetupPictureStore {
		return true
	}
	value, ok := strings.CutPrefix(store, "oa-chat-")
	if !ok || len(value) != 24 {
		return false
	}
	return strings.Trim(value, "0123456789abcdef") == ""
}

// ChatStore is the chat store name of the folder whose file identity is
// fileKey.
func ChatStore(fileKey string) string {
	sum := sha256.Sum256([]byte("directory-file:" + fileKey))
	return "oa-chat-" + hex.EncodeToString(sum[:12])
}
