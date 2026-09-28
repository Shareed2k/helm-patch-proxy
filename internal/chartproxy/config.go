package chartproxy

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Config lists the upstream charts to publish and how to patch them.
type Config struct {
	Listen string      `yaml:"listen"`
	TLS    TLSConfig   `yaml:"tls"`
	Cache  string      `yaml:"cache"` // gocloud.dev/blob URL (file://, gs://, s3://); empty disables the cache
	Charts []ChartSpec `yaml:"charts"`
}

type TLSConfig struct {
	CertFile string `yaml:"certFile"`
	KeyFile  string `yaml:"keyFile"`
}

// ChartSpec mirrors a Chart.yaml dependency entry plus the patches to apply.
type ChartSpec struct {
	Repository string      `yaml:"repository"`
	Chart      string      `yaml:"chart"`
	Version    string      `yaml:"version"`
	Username   string      `yaml:"username"`
	Password   string      `yaml:"password"`
	PlainHTTP  bool        `yaml:"plainHTTP"`
	Patches    []PatchSpec `yaml:"patches"`
	Values     yaml.Node   `yaml:"values"`
}

// PatchSpec is one git-style diff applied to the pristine upstream chart files.
type PatchSpec struct {
	File     string `yaml:"file"`
	Required bool   `yaml:"required"`
	data     []byte
}

// LoadConfig reads the config, expands ${ENV} in credentials and loads patch files
// relative to the config's directory. It reports every invalid chart at once.
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.Listen = cmp.Or(cfg.Listen, ":8080")

	dir := filepath.Dir(path)
	var errs []error
	for i := range cfg.Charts {
		c := &cfg.Charts[i]
		c.Username = os.ExpandEnv(c.Username)
		c.Password = os.ExpandEnv(c.Password)
		if err := c.validate(); err != nil {
			errs = append(errs, fmt.Errorf("charts[%d]: %w", i, err))
			continue
		}
		for j := range c.Patches {
			p := &c.Patches[j]
			if !filepath.IsAbs(p.File) {
				p.File = filepath.Join(dir, p.File)
			}
			if p.data, err = os.ReadFile(p.File); err != nil {
				errs = append(errs, fmt.Errorf("charts[%d]: %w", i, err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c ChartSpec) validate() error {
	hasScheme := strings.HasPrefix(c.Repository, "oci://") ||
		strings.HasPrefix(c.Repository, "http://") ||
		strings.HasPrefix(c.Repository, "https://")
	switch {
	case !hasScheme:
		return fmt.Errorf("repository %q: want oci://, http:// or https://", c.Repository)
	case c.Chart == "":
		return errors.New("chart is required")
	case c.Version == "":
		return errors.New("version is required")
	case c.Values.Kind != 0 && c.Values.Kind != yaml.MappingNode:
		return errors.New("values must be a mapping")
	}
	return nil
}

// ref identifies a chart in logs and errors; it never includes credentials.
func (c ChartSpec) ref() string {
	return c.Repository + "/" + c.Chart + "@" + c.Version
}
