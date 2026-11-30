package config

import (
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type Enrollment struct {
	PublicURL           string             `json:"public_url"`
	HubURL              string             `json:"hub_url"`
	CAFile              string             `json:"ca_file"`
	ManagementTokenFile string             `json:"management_token_file"`
	ReleaseDir          string             `json:"release_dir"`
	V2                  *EnrollmentRelease `json:"v2,omitempty"`
}

type EnrollmentRelease struct {
	RoutesReleaseDir  string `json:"routes_release_dir,omitempty"`
	TrafficReleaseDir string `json:"traffic_release_dir,omitempty"`
	HubURL            string `json:"hub_url"`
	CAFile            string `json:"ca_file"`
	ReleaseDir        string `json:"release_dir"`
}

func (e Enrollment) Validate() error {
	if e.V2 != nil {
		if d := e.V2.TrafficReleaseDir; d != "" && (!filepath.IsAbs(d) || filepath.Clean(d) != d || d == e.ReleaseDir || d == e.V2.ReleaseDir) {
			return errors.New("traffic_release_dir must be a separate clean absolute path")
		}
		if d := e.V2.RoutesReleaseDir; d != "" && (!filepath.IsAbs(d) || filepath.Clean(d) != d || d == e.ReleaseDir || d == e.V2.ReleaseDir || d == e.V2.TrafficReleaseDir) {
			return errors.New("routes_release_dir must be a separate clean absolute path")
		}
		copy := e
		copy.V2 = nil
		copy.HubURL, copy.CAFile, copy.ReleaseDir = e.V2.HubURL, e.V2.CAFile, e.V2.ReleaseDir
		if err := copy.Validate(); err != nil {
			return err
		}
	}
	for _, raw := range []string{e.PublicURL, e.HubURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "'\"`$\\\n\r\t ") {
			return errors.New("enrollment URLs must be HTTPS origins without credentials, paths or shell characters")
		}
	}
	for _, path := range []string{e.CAFile, e.ManagementTokenFile, e.ReleaseDir} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return errors.New("enrollment paths must be clean absolute paths")
		}
	}
	return nil
}
func (e Enrollment) ReadMaterials() (string, string, error) {
	info, err := os.Lstat(e.ManagementTokenFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", "", errors.New("management token requires private regular file")
	}
	data, err := os.ReadFile(e.ManagementTokenFile)
	if err != nil {
		return "", "", errors.New("management token unavailable")
	}
	token := strings.TrimSpace(string(data))
	if _, err = hex.DecodeString(token); err != nil || len(token) != 64 {
		return "", "", errors.New("invalid management token")
	}
	ca, err := ReadEnrollmentCA(e.CAFile)
	if err != nil {
		return "", "", err
	}
	return token, ca, nil
}

func ReadEnrollmentCA(path string) (string, error) {
	ca, err := os.ReadFile(path)
	if err != nil || len(ca) > 16384 {
		return "", errors.New("enrollment CA unavailable")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return "", errors.New("invalid enrollment CA")
	}
	return string(ca), nil
}
