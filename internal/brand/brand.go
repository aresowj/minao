// Package brand centralizes user-facing names and default location segments so
// the product can be renamed without scattering literals across the codebase.
package brand

const (
	// Name is the machine-facing product and executable name.
	Name = "minao"
	// DisplayName is the user-facing product name.
	DisplayName = "Minao"
	// Tagline is the short product description.
	Tagline = "Independent reviews from AI and humans."
	// ModulePath is the Go module path for the project.
	ModulePath = "github.com/aresowj/minao"

	// EnvPrefix prefixes project-specific environment variables.
	EnvPrefix = "MINAO_"

	// ConfigDirName is the per-user configuration directory segment.
	ConfigDirName = "minao"
	// StateDirName is the per-user state directory segment.
	StateDirName = "minao"
	// CacheDirName is the per-user cache directory segment.
	CacheDirName = "minao"
	// ConfigFileName is the default configuration file name.
	ConfigFileName = "config.json"
	// AssetsDirName is the default directory for replaceable brand assets.
	AssetsDirName = "assets"
)
