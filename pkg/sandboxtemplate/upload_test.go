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

package sandboxtemplate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidCopySource(t *testing.T) {
	for _, tt := range []struct {
		src   string
		valid bool
	}{
		{src: ""},
		{src: "/src"},
		{src: ".."},
		{src: "../src"},
		{src: "dir/../../src"},
		{src: ".", valid: true},
		{src: "src", valid: true},
		{src: "dir/../src", valid: true},
		{src: "..data", valid: true},
	} {
		t.Run(tt.src, func(t *testing.T) {
			assert.Equal(t, tt.valid, ValidCopySource(tt.src))
		})
	}
}

func TestUploadFilesHash(t *testing.T) {
	for _, tt := range []struct {
		name, hash string
		valid      bool
	}{
		{"lower hex", strings.Repeat("0123456789abcdef", 4), true},
		{"empty", "", false}, {"short", strings.Repeat("a", 63), false},
		{"long", strings.Repeat("a", 65), false}, {"upper hex", strings.Repeat("A", 64), false},
		{"non hex", strings.Repeat("g", 64), false}, {"newline", strings.Repeat("a", 64) + "\n", false},
		{"path", "../" + strings.Repeat("a", 64), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.valid, ValidFilesHash(tt.hash))
			if tt.valid {
				assert.Equal(t, "/blobs/"+tt.hash+".tar.gz", BlobPath(tt.hash))
			}
		})
	}
}
