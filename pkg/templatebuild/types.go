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

// Package templatebuild defines backend-independent Build observations and instructions.
package templatebuild

import (
	"errors"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ValidID recognizes Build UUIDs. Template names can also be UUIDs.
func ValidID(id string) bool {
	return uuid.Validate(id) == nil
}

var tagPattern = regexp.MustCompile(`^[a-z0-9._-]+$`)

// Normalize trims and lowercases template names and tags.
func Normalize(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// ValidateTag checks a normalized tag or Build ID in a reference.
func ValidateTag(tag string) error {
	if !tagPattern.MatchString(tag) {
		return errors.New("template tag must contain only letters, digits, dots, underscores, and hyphens")
	}
	return nil
}

// ParseReference parses a template name with an optional tag or Build ID.
func ParseReference(value string) (name, tag string, err error) {
	name, tag, tagged := strings.Cut(value, ":")
	name, tag = Normalize(name), Normalize(tag)
	if err = ValidateName(name); err == nil && tagged {
		err = ValidateTag(tag)
	}
	return name, tag, err
}

var namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9_]*[a-z0-9])?$`)

// ValidateName checks the template name stored as a label value.
// Kubernetes resource names such as the Build ID have their own validation.
func ValidateName(name string) error {
	if len(name) > 63 || !namePattern.MatchString(name) {
		return errors.New("template name must be 1-63 lowercase letters or digits with optional internal hyphens or underscores")
	}
	return nil
}

// IsNewer compares Build creation or tag assignment times and breaks ties by Build ID.
func IsNewer(candidateTime time.Time, candidateID string, currentTime time.Time, currentID string) bool {
	return candidateTime.After(currentTime) || candidateTime.Equal(currentTime) && candidateID > currentID
}

// State describes progress. A Ready Build may still be ineligible for delivery.
type State uint8

const (
	Pending State = iota
	Running
	Ready
	Failed
)

// Step describes one command or file copy with its effective execution context.
type Step struct {
	Command *Command `json:"command,omitempty"`
	Copy    *Copy    `json:"copy,omitempty"`
}

type Command struct {
	Command string            `json:"command"`
	User    string            `json:"user,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

type Copy struct {
	Src       string `json:"src"`
	Dest      string `json:"dest"`
	User      string `json:"user,omitempty"`
	Mode      *int32 `json:"mode,omitempty"`
	FilesHash string `json:"filesHash,omitempty"`
}

var filesHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func ValidFilesHash(value string) bool {
	return filesHashPattern.MatchString(value)
}

// ValidCopySource reports whether src is relative to the uploaded build context.
func ValidCopySource(src string) bool {
	return src != "" && !path.IsAbs(src) && !strings.HasPrefix(path.Clean(src)+"/", "../")
}

func BlobPath(filesHash string) string {
	return "/blobs/" + filesHash + ".tar.gz"
}

// ReservedMetadataKey returns a system-owned key in user-supplied template
// metadata, including metadata on embedded resources, or an empty string.
func ReservedMetadataKey(labels, annotations map[string]string) string {
	for _, fields := range []map[string]string{labels, annotations} {
		for key := range fields {
			domain, _, qualified := strings.Cut(key, "/")
			if qualified && (domain == "agents.kruise.io" || strings.HasSuffix(domain, ".agents.kruise.io")) {
				return key
			}
		}
	}
	return ""
}
