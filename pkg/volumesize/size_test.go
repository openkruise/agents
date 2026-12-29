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

package volumesize

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestParse(t *testing.T) {
	for _, tt := range []struct {
		raw       string
		wantBytes int64
		wantError string
	}{
		{raw: "1.5Gi", wantBytes: 3 << 29},
		{raw: "1.1", wantBytes: 2},
		{raw: "1E", wantBytes: 1e18},
		{raw: "7Ei", wantBytes: 7 << 60},
		{raw: "8Ei", wantError: "exceeds"},
		{raw: "9223372036854775807", wantBytes: math.MaxInt64},
		{raw: "9.223372036854775807E18", wantBytes: math.MaxInt64},
		{raw: "9223372036854775808", wantError: "exceeds"},
		{raw: "9007199254740991.9990234375Ki", wantBytes: math.MaxInt64},
		{raw: "9007199254740991.9991Ki", wantError: "exceeds"},
		{raw: "1e-4294967295", wantBytes: 1},
		{raw: "1e4294967296", wantError: "exponent out of range"},
		{raw: "0", wantError: "positive value"},
		{raw: "-1Gi", wantError: "positive value"},
		{raw: "x1e-20", wantError: `invalid storage size "x1e-20": ` + resource.ErrFormatWrong.Error()},
	} {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := Parse(tt.raw)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantBytes, got)
		})
	}
}
