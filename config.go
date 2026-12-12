package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type configuration struct {
	StateDir string         `json:"state_dir"`
	Clients  []clientConfig `json:"clients"`
}

type clientConfig struct {
	Name        string        `json:"name"`
	Region      string        `json:"region"`
	PatchURL    string        `json:"patch_url"`
	ManifestURL string        `json:"manifest_url"`
	UpgradeINI  string        `json:"autoupgrade_url"`
	PasswordEnv string        `json:"password_env"`
	Interval    string        `json:"interval"`
	Timeout     string        `json:"timeout"`
	Parallel    int           `json:"parallel"`
	Mode        string        `json:"mode"`
	Layout      string        `json:"layout"`
	Include     []string      `json:"include"`
	Exclude     []string      `json:"exclude"`
	OnlyExt     []string      `json:"only_ext"`
	Storage     storageConfig `json:"storage"`

	passwords     []string
	poll, timeout time.Duration
	extensions    []string
}

type storageConfig struct {
	Type     string `json:"type"`
	Folder   string `json:"folder"`
	Bucket   string `json:"bucket"`
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	Prefix   string `json:"prefix"`
	Profile  string `json:"profile"`
}

var clientNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func readConfig(filename string) (configuration, error) {
	file, err := os.Open(filename)
	if err != nil {
		return configuration{}, err
	}
	defer file.Close()
	base, err := filepath.Abs(filepath.Dir(filename))
	if err != nil {
		return configuration{}, err
	}
	return decodeConfig(file, base)
}

func decodeConfig(input io.Reader, base string) (configuration, error) {
	var cfg configuration
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return cfg, fmt.Errorf("expected a single JSON configuration object")
	}
	if len(cfg.Clients) == 0 {
		return cfg, fmt.Errorf("configure at least one client")
	}
	if cfg.StateDir == "" {
		cfg.StateDir = "./state"
	}
	cfg.StateDir = relativeTo(base, cfg.StateDir)
	seen := make(map[string]bool)
	for i := range cfg.Clients {
		c := &cfg.Clients[i]
		name := strings.ToLower(c.Name)
		if seen[name] {
			return cfg, fmt.Errorf("duplicate client %q", c.Name)
		}
		seen[name] = true
		if c.Storage.Folder != "" {
			c.Storage.Folder = filepath.Join(relativeTo(base, c.Storage.Folder), c.Name)
		}
		if err := c.prepare(); err != nil {
			return cfg, fmt.Errorf("client %q: %w", c.Name, err)
		}
		if c.Storage.Type == "s3" || c.Storage.Type == "r2" {
			c.Storage.Prefix = joinPrefix(c.Storage.Prefix, c.Name)
		}
	}
	return cfg, nil
}

func relativeTo(base, name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(base, name)
}

func joinPrefix(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "/" + name
}

func httpURL(value string) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.Fragment != "" {
		return nil, fmt.Errorf("expected an HTTP(S) URL")
	}
	return u, nil
}

func (c *clientConfig) prepare() error {
	if !clientNamePattern.MatchString(c.Name) {
		return fmt.Errorf("invalid client name")
	}
	if c.Region != "" {
		region, ok := regions[strings.ToLower(c.Region)]
		if !ok {
			return fmt.Errorf("unknown region %q", c.Region)
		}
		c.passwords = region.Passwords
		if c.PatchURL == "" && c.UpgradeINI == "" {
			c.PatchURL = region.PatchURL
		}
	}
	if c.PasswordEnv != "" {
		password, ok := os.LookupEnv(c.PasswordEnv)
		if !ok || password == "" {
			return fmt.Errorf("set environment variable %s for the IOP password", c.PasswordEnv)
		}
		c.passwords = append([]string{password}, c.passwords...)
	}
	if c.PatchURL == "" && c.UpgradeINI == "" {
		return fmt.Errorf("set patch_url, autoupgrade_url, or region")
	}
	for _, field := range []struct{ name, value string }{{"patch_url", c.PatchURL}, {"manifest_url", c.ManifestURL}, {"autoupgrade_url", c.UpgradeINI}} {
		if field.value != "" {
			if _, err := httpURL(field.value); err != nil {
				return fmt.Errorf("%s: %w", field.name, err)
			}
		}
	}
	if c.Mode == "" {
		c.Mode = "mirror"
	}
	if c.Mode != "mirror" && c.Mode != "extract" {
		return fmt.Errorf("mode must be mirror or extract")
	}
	if c.Layout != "" && (c.Layout != "clean" || c.Mode != "extract") {
		return fmt.Errorf("layout must be empty, or clean with extract mode")
	}
	if c.Parallel == 0 {
		c.Parallel = 5
	}
	if c.Parallel < 1 || c.Parallel > 64 {
		return fmt.Errorf("parallel must be between 1 and 64")
	}
	if c.Interval == "" {
		c.Interval = "5m"
	}
	if c.Timeout == "" {
		c.Timeout = "30m"
	}
	var err error
	c.poll, err = time.ParseDuration(c.Interval)
	if err != nil || c.poll <= 0 {
		return fmt.Errorf("interval must be a positive Go duration")
	}
	c.timeout, err = time.ParseDuration(c.Timeout)
	if err != nil || c.timeout <= 0 {
		return fmt.Errorf("timeout must be a positive Go duration")
	}
	c.extensions = expandExtensions(c.OnlyExt)
	return c.Storage.validate()
}

func (s *storageConfig) validate() error {
	switch s.Type {
	case "local":
		if s.Folder == "" {
			return fmt.Errorf("local storage requires folder")
		}
	case "s3", "r2":
		if s.Bucket == "" {
			return fmt.Errorf("%s storage requires bucket", s.Type)
		}
		if s.Endpoint != "" {
			if _, err := httpURL(s.Endpoint); err != nil {
				return fmt.Errorf("storage endpoint: %w", err)
			}
			s.Endpoint = strings.TrimRight(s.Endpoint, "/")
		}
		if s.Type == "r2" {
			if s.Endpoint == "" {
				return fmt.Errorf("r2 storage requires an S3 API endpoint")
			}
			if s.Region == "" {
				s.Region = "auto"
			}
		}
		s.Prefix = strings.Trim(s.Prefix, "/")
		if s.Prefix != "" && !safePath(s.Prefix) {
			return fmt.Errorf("invalid storage prefix")
		}
	default:
		return fmt.Errorf("storage type must be local, s3, or r2")
	}
	return nil
}
