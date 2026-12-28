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
	"path"
	"regexp"
	"strconv"
	"strings"
)

// IDPrefix starts every generated template Build ID.
const IDPrefix = "st-"

// IDSuffixLength is the length of the random portion of a Build ID.
const IDSuffixLength = 20

var idPattern = regexp.MustCompile("^" + IDPrefix + "[a-z0-9]{" + strconv.Itoa(IDSuffixLength) + "}$")

// ValidID reports whether the value has the generated Build ID format.
func ValidID(value string) bool {
	return idPattern.MatchString(value)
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
