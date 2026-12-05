package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"filippo.io/age"
	"gopkg.in/yaml.v3"

	"github.com/sahil-shubham/bhatti/pkg"
)

const clusterStateFile = "cluster.json"

type clusterIdentity struct {
	ID          string   `json:"cluster_id"`
	Name        string   `json:"node_name"`
	Role        string   `json:"role"`
	Bootstrap   bool     `json:"bootstrap_pending,omitempty"`
	Seeds       []string `json:"seeds,omitempty"`
	SeedThrough uint64   `json:"seed_through,omitempty"`
}

type clusterKeys struct {
	caCert, caKey, nodeCert, nodeKey, ageKey []byte
}

func clusterStatePath(dataDir string) string {
	return filepath.Join(dataDir, "cluster", clusterStateFile)
}

func clusterStateExists(dataDir string) (bool, error) {
	_, err := os.Lstat(clusterStatePath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func validateClusterKeys(id clusterIdentity, keys clusterKeys) error {
	pair, err := tls.X509KeyPair(keys.nodeCert, keys.nodeKey)
	if err != nil {
		return fmt.Errorf("load cluster node keypair: %w", err)
	}
	cert := pair.Leaf
	if cert.Subject.CommonName != id.Name || !slices.Contains(cert.Subject.OrganizationalUnit, id.Role) {
		return errors.New("cluster certificate does not match the persisted node name and role")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(keys.caCert) {
		return errors.New("invalid cluster CA certificate")
	}
	chains, err := cert.Verify(x509.VerifyOptions{Roots: roots})
	if err != nil {
		return fmt.Errorf("verify cluster node certificate: %w", err)
	}
	chain := chains[0]
	if chain[len(chain)-1].Subject.CommonName != "bhatti cluster "+id.ID {
		return errors.New("cluster CA does not match the persisted cluster ID")
	}
	if id.Role == "member" {
		if _, err := age.ParseX25519Identity(string(bytes.TrimSpace(keys.ageKey))); err != nil {
			return errors.New("invalid cluster age key")
		}
	}
	return nil
}

func readClusterFiles(cfg *pkg.Config, name string) (clusterIdentity, clusterKeys, error) {
	var id clusterIdentity
	var keys clusterKeys
	data, err := os.ReadFile(clusterStatePath(cfg.DataDir))
	if err != nil {
		return id, keys, fmt.Errorf("load cluster identity (run cluster init or cluster join first): %w", err)
	}
	if err := json.Unmarshal(data, &id); err != nil {
		return id, keys, fmt.Errorf("decode cluster identity: %w", err)
	}
	if id.ID == "" || id.Name != name || id.Role != cfg.Cluster.Role || id.Bootstrap && id.Role != "member" {
		return id, keys, errors.New("cluster identity does not match the configured node name and role")
	}
	tlsDir := filepath.Join(cfg.DataDir, "cluster", "tls")
	files := map[string]*[]byte{
		filepath.Join(tlsDir, "ca.crt"):   &keys.caCert,
		filepath.Join(tlsDir, "node.crt"): &keys.nodeCert,
		filepath.Join(tlsDir, "node.key"): &keys.nodeKey,
	}
	caPath := filepath.Join(tlsDir, "ca.key")
	agePath := filepath.Join(cfg.DataDir, "age.key")
	if id.Role == "member" {
		files[caPath] = &keys.caKey
		files[agePath] = &keys.ageKey
	} else if err := requireWitnessWithoutKeys(caPath, agePath); err != nil {
		return id, keys, err
	}
	for path, target := range files {
		*target, err = os.ReadFile(path)
		if err != nil {
			return id, keys, err
		}
	}
	return id, keys, validateClusterKeys(id, keys)
}

func requireWitnessWithoutKeys(paths ...string) error {
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return err
			}
			return fmt.Errorf("a witness cannot hold %s; use a fresh data directory", path)
		}
	}
	return nil
}

// stageClusterConfig leaves unknown fields and the rest of the YAML intact.
// Stage before admission so a bad path cannot waste a one-time token.
func stageClusterConfig(cfg *pkg.Config, clusterCfg pkg.ClusterConfig) (path, staged string, err error) {
	path = cfg.ConfigPath
	mode := os.FileMode(0600)
	var doc yaml.Node
	if path == "" {
		path = filepath.Join(cfg.DataDir, "config.yaml")
	} else {
		// Update the selected config, not a symlink that selects it.
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return "", "", err
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", "", err
		}
		mode = info.Mode().Perm()
		data, err := os.ReadFile(path)
		if err != nil {
			return "", "", err
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return "", "", err
		}
	}
	if len(doc.Content) == 0 || doc.Content[0].Tag == "!!null" {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return "", "", errors.New("cluster configuration needs a YAML mapping at the root")
	}
	var section yaml.Node
	if err := section.Encode(clusterCfg); err != nil {
		return "", "", err
	}
	idx := -1
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value == "cluster" {
			idx = i + 1
			break
		}
	}
	if idx == -1 {
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "cluster"}, &section)
	} else {
		root.Content[idx] = &section
	}
	data, err := yaml.Marshal(&doc)
	if err != nil {
		return "", "", err
	}
	staged, err = stageFile(path, data, mode)
	return path, staged, err
}

func stageFile(path string, data []byte, mode os.FileMode) (string, error) {
	file, err := os.CreateTemp(filepath.Dir(path), ".cluster-write-*")
	if err != nil {
		return "", err
	}
	name := file.Name()
	ok := false
	defer func() {
		if !ok {
			_ = file.Close()
			_ = os.Remove(name)
		}
	}()
	if _, err := file.Write(data); err != nil {
		return "", err
	}
	if err := file.Chmod(mode); err != nil {
		return "", err
	}
	if err := file.Sync(); err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	ok = true
	return name, nil
}

func syncClusterDir(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func writeClusterPrivate(path string, data []byte) error {
	staged, err := stageFile(path, data, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	if err := os.Rename(staged, path); err != nil {
		return err
	}
	return syncClusterDir(filepath.Dir(path))
}

func writeClusterIdentity(path string, id clusterIdentity) error {
	data, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	return writeClusterPrivate(path, append(data, '\n'))
}

// publishCluster writes the marker before the config switch. A daemon that
// starts between the two refuses standalone mode rather than opening a replica
// for local migrations or writes.
func publishCluster(dataDir, configPath, stagedConfig string, id clusterIdentity, keys clusterKeys) error {
	stage, err := os.MkdirTemp(dataDir, ".cluster-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	tlsDir := filepath.Join(stage, "tls")
	if err := os.Mkdir(tlsDir, 0700); err != nil {
		return err
	}
	if err := validateClusterKeys(id, keys); err != nil {
		return err
	}
	for name, data := range map[string][]byte{"ca.crt": keys.caCert, "ca.key": keys.caKey, "node.crt": keys.nodeCert, "node.key": keys.nodeKey} {
		if len(data) > 0 {
			if err := writeClusterPrivate(filepath.Join(tlsDir, name), data); err != nil {
				return err
			}
		}
	}
	if err := writeClusterIdentity(filepath.Join(stage, clusterStateFile), id); err != nil {
		return err
	}
	if err := os.Rename(stage, filepath.Join(dataDir, "cluster")); err != nil {
		return err
	}
	if err := syncClusterDir(dataDir); err != nil {
		return err
	}
	if len(keys.ageKey) > 0 && !id.Bootstrap {
		if err := writeClusterPrivate(filepath.Join(dataDir, "age.key"), keys.ageKey); err != nil {
			return err
		}
	}
	if err := os.Rename(stagedConfig, configPath); err != nil {
		return fmt.Errorf("cluster identity is installed but the config switch failed: %w", err)
	}
	return syncClusterDir(filepath.Dir(configPath))
}
