package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const (
	maxManifestBytes = 128 << 20
	maxIOPExpansion  = 1 << 32
)

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

type temporaryFile struct{ *os.File }

func newTemporaryFile() (*temporaryFile, error) {
	f, err := os.CreateTemp("", "losa-updater-*")
	if err != nil {
		return nil, err
	}
	return &temporaryFile{f}, nil
}

func (f *temporaryFile) cleanup() {
	f.Close()
	os.Remove(f.Name())
}

func remoteFile(ctx context.Context, address string, limit int64) (*temporaryFile, error) {
	if _, err := httpURL(address); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", req.URL.Redacted(), resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("upstream reports %d bytes, exceeding the %d-byte limit", resp.ContentLength, limit)
	}
	f, err := newTemporaryFile()
	if err != nil {
		return nil, err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	if err == nil && n > limit {
		err = fmt.Errorf("response exceeds %d bytes", limit)
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.cleanup()
		return nil, err
	}
	return f, nil
}

func resourceURL(base *url.URL, name string) string {
	u := *base
	escaped := strings.Split(name, "/")
	for i := range escaped {
		escaped[i] = url.PathEscape(escaped[i])
	}
	u.RawPath = strings.TrimRight(u.EscapedPath(), "/") + "/" + strings.Join(escaped, "/")
	u.Path = strings.TrimRight(u.Path, "/") + "/" + name
	return u.String()
}

func (c clientConfig) discover(ctx context.Context) (*url.URL, string, []patchEntry, error) {
	patchURL := c.PatchURL
	if c.UpgradeINI != "" {
		ini, err := remoteFile(ctx, c.UpgradeINI, 1<<20)
		if err != nil {
			return nil, "", nil, fmt.Errorf("autoupgrade INI: %w", err)
		}
		defer ini.cleanup()
		sections, err := parseINI(ini)
		if err != nil {
			return nil, "", nil, err
		}
		value := sections["autoupgrade_info"]["patch_url"]
		if value != "" {
			origin, _ := httpURL(c.UpgradeINI)
			ref, err := url.Parse(value)
			if err != nil {
				return nil, "", nil, err
			}
			patchURL = origin.ResolveReference(ref).String()
		}
	}
	base, err := httpURL(patchURL)
	if err != nil {
		return nil, "", nil, fmt.Errorf("patch_url: %w", err)
	}
	manifestURL := c.ManifestURL
	if manifestURL == "" {
		manifestURL = resourceURL(base, "server_patch.cfg.iop")
	}
	packed, err := remoteFile(ctx, manifestURL, maxManifestBytes)
	if err != nil {
		return nil, "", nil, fmt.Errorf("get patch manifest: %w", err)
	}
	defer packed.cleanup()
	var input *os.File = packed.File
	var signature [4]byte
	packed.ReadAt(signature[:], 0)
	manifestAddress, _ := httpURL(manifestURL)
	if strings.HasSuffix(strings.ToLower(manifestAddress.Path), ".iop") || string(signature[:]) == "PK\x03\x04" {
		decoded, err := newTemporaryFile()
		if err != nil {
			return nil, "", nil, err
		}
		defer decoded.cleanup()
		if _, err := decodeIOP(ctx, packed.File, "server_patch.cfg", c.passwords, decoded.File, maxManifestBytes); err != nil {
			return nil, "", nil, fmt.Errorf("decode patch manifest: %w", err)
		}
		if _, err := decoded.Seek(0, io.SeekStart); err != nil {
			return nil, "", nil, err
		}
		input = decoded.File
	}
	entries, err := parseManifest(input)
	return base, manifestURL, entries, err
}
