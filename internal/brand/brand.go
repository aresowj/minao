// Package brand centralizes user-facing names and default location segments so
// the product can be renamed without scattering literals across the codebase.
package brand

const (
	// Name is the machine-facing product and executable name.
	Name = "freshayes"
	// DisplayName is the user-facing product name.
	DisplayName = "FreshAyes"
	// Tagline is the short product description.
	Tagline = "Independent reviews from AI and humans."
	// ModulePath is the Go module path for the project.
	ModulePath = "github.com/aresowj/freshayes"

	// EnvPrefix prefixes project-specific environment variables.
	EnvPrefix = "FRESHAYES_"

	// ConfigDirName is the per-user configuration directory segment.
	ConfigDirName = "freshayes"
	// StateDirName is the per-user state directory segment.
	StateDirName = "freshayes"
	// CacheDirName is the per-user cache directory segment.
	CacheDirName = "freshayes"
	// ConfigFileName is the default configuration file name.
	ConfigFileName = "config.json"
	// AssetsDirName is the default directory for replaceable brand assets.
	AssetsDirName = "assets"
)
