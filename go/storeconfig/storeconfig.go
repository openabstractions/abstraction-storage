// Package storeconfig holds the names a store host and its callers share: the
// configuration keys of the local stores, the store that keeps Setup's
// pictures, and the manifest roles a model loan carries.
package storeconfig

import (
	"path/filepath"
	"strings"
)

// StoreRootsKey is the configuration key naming the local folders OA keeps
// as stores, by store name.
const StoreRootsKey = "storage.local_store_roots"

// ConfigKeys are the configuration keys inventoryd reads through the
// runtime's config service, which its registration lists in config_keys.
func ConfigKeys() []string { return []string{StoreRootsKey} }

// SetupPictureStore names the store that keeps the pictures Setup places.
const SetupPictureStore = "oa-picture"

// Manifest roles of the parts of a model.
const (
	RoleWeights       = "weights"
	RoleWeightsConfig = "weights.config"
	RoleTemplate      = "template"
	RoleParams        = "params"
	RoleLicense       = "license"
	RoleProjector     = "projector"
	RoleVAE           = "vae"
	RoleDoc           = "doc"
	RoleTextEncoder   = "text_encoder"
	RoleAudioVAE      = "audio_vae"
	RoleUpscaler      = "upscaler"
)

// LentRoles are the manifest roles a model residency loan carries. residencyd
// lends these entries, and the runtime enrols a model for Borrow by the
// digests of the same entries.
var LentRoles = []string{RoleWeights, RoleProjector, RoleWeightsConfig, RoleTemplate, RoleVAE, RoleTextEncoder, RoleAudioVAE, RoleUpscaler}

// LocalData is the per-user application data folder of an account on goos,
// with home as its home folder and getenv reading its environment.
func LocalData(goos, home string, getenv func(string) string) string {
	return accountEnv{GOOS: goos, Home: home, Getenv: getenv}.LocalData()
}

// accountEnv is an account's operating system, home folder and environment.
type accountEnv struct {
	GOOS   string
	Home   string
	Getenv func(string) string
}

func (e accountEnv) env(k string) string {
	if e.Getenv == nil {
		return ""
	}
	return strings.TrimSpace(e.Getenv(k))
}

// LocalData is %LOCALAPPDATA% on Windows, ~/Library/Application Support on
// macOS and $XDG_DATA_HOME or ~/.local/share elsewhere.
func (e accountEnv) LocalData() string {
	switch e.GOOS {
	case "windows":
		if v := e.env("LOCALAPPDATA"); v != "" {
			return v
		}
		return filepath.Join(e.Home, "AppData", "Local")
	case "darwin":
		return filepath.Join(e.Home, "Library", "Application Support")
	default:
		if v := e.env("XDG_DATA_HOME"); v != "" {
			return v
		}
		return filepath.Join(e.Home, ".local", "share")
	}
}

// DigestRecordPath is where inventoryd keeps its digest record: a folder
// private to the account in the per-user cache class under LocalData, never
// inside a store.
func DigestRecordPath(goos, home string, getenv func(string) string) string {
	return filepath.Join(LocalData(goos, home, getenv), "OpenAbstractions", "providers", "inventoryd", "digests.json")
}
