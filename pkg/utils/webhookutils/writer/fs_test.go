/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package writer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openkruise/agents/pkg/utils/webhookutils/generator"
)

func TestPrepareToWrite(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "cert-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tempDir)

	// Test directory creation
	testDir := tempDir + "/new-dir"
	err = prepareToWrite(testDir)
	if err != nil {
		t.Fatalf("prepareToWrite failed: %v", err)
	}

	info, err := os.Stat(testDir)
	if err != nil {
		t.Fatalf("Failed to stat test dir: %v", err)
	}
	if !info.IsDir() {
		t.Errorf("Expected %s to be a directory", testDir)
	}
	// prepareToWrite creates the directory with mode 0755, which the process
	// umask then restricts. Compare with a directory created the same way so
	// the test does not depend on the umask of the machine running it.
	refDir := filepath.Join(t.TempDir(), "ref-dir")
	if err := os.Mkdir(refDir, 0755); err != nil {
		t.Fatalf("Failed to create reference dir: %v", err)
	}
	refInfo, err := os.Stat(refDir)
	if err != nil {
		t.Fatalf("Failed to stat reference dir: %v", err)
	}
	if mode, want := info.Mode().Perm(), refInfo.Mode().Perm(); mode != want {
		t.Errorf("Expected directory permissions %o (requested 0755), got %o", want, mode)
	}
}

func TestWriteCertsToDirRejectsUnsafePath(t *testing.T) {
	rootDir := t.TempDir()
	workDir := filepath.Join(rootDir, "work")
	if err := os.Mkdir(workDir, 0755); err != nil {
		t.Fatalf("create work directory: %v", err)
	}
	t.Chdir(workDir)

	unsafeDir := filepath.Join(rootDir, "unsafe-cert-dir")
	if err := WriteCertsToDir("../unsafe-cert-dir", nil); err == nil {
		t.Fatal("WriteCertsToDir accepted an unsafe path")
	}
	if _, err := os.Stat(unsafeDir); !os.IsNotExist(err) {
		t.Fatalf("unsafe directory was created before validation: %v", err)
	}
}

func TestCertToProjectionMap(t *testing.T) {
	artifacts := &generator.Artifacts{
		CAKey:  []byte("ca-key"),
		CACert: []byte("ca-cert"),
		Cert:   []byte("cert"),
		Key:    []byte("key"),
	}

	projectionMap := certToProjectionMap(artifacts)

	tests := []struct {
		name         string
		expectedMode os.FileMode
	}{
		{CAKeyName, 0600},
		{CACertName, 0644},
		{ServerCertName, 0644},
		{ServerCertName2, 0644},
		{ServerKeyName, 0600},
		{ServerKeyName2, 0600},
	}

	for _, tt := range tests {
		proj, ok := projectionMap[tt.name]
		if !ok {
			t.Errorf("Missing entry for %s in projection map", tt.name)
			continue
		}
		if proj.Mode != tt.expectedMode {
			t.Errorf("Expected mode %o for %s, got %o", tt.expectedMode, tt.name, proj.Mode)
		}
	}
}
