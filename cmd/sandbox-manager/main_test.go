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

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateE2BTimeoutFlags(t *testing.T) {
	cases := []struct {
		name        string
		maxTimeout  int
		expectError string
	}{
		{name: "ok-default", maxTimeout: 2592000, expectError: ""},
		{name: "ok-small", maxTimeout: 60, expectError: ""},
		{name: "zero", maxTimeout: 0, expectError: "--e2b-max-timeout must be greater than 0"},
		{name: "negative", maxTimeout: -1, expectError: "--e2b-max-timeout must be greater than 0"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateE2BTimeoutFlags(tc.maxTimeout)
			if tc.expectError == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectError)
			}
		})
	}
}

func TestValidateListenerPorts(t *testing.T) {
	cases := []struct {
		name                string
		metricsPort         int
		customPort          int
		controlPort         int
		memberlistBindPort  int
		disableEnvoyExtProc bool
		disableAuth         bool
		expectError         string
	}{
		{name: "auth disabled releases custom port", disableAuth: true, customPort: 8081, controlPort: 8081},
		{name: "auth disabled preserves range check", disableAuth: true, customPort: 65536, expectError: "--custom-template-port"},
		{name: "auth disabled preserves other conflicts", disableAuth: true, customPort: 8081, controlPort: 7946, expectError: "--memberlist-bind-port"},
		{name: "custom templates", customPort: 8081, controlPort: 8080},
		{name: "negative template port", customPort: -1, expectError: "--custom-template-port"},
		{name: "template port too large", customPort: 65536, expectError: "--custom-template-port"},
		{name: "template overlaps control API", customPort: 8080, controlPort: 8080, expectError: "--port"},
		{name: "template overlaps metrics", customPort: 9090, metricsPort: 9090, expectError: "--metrics-port"},
		{name: "template overlaps memberlist", customPort: 7946, expectError: "--memberlist-bind-port"},
		{name: "template overlaps route refresh", customPort: 7789, expectError: "route refresh"},
		{name: "template overlaps ext-proc", customPort: 9002, expectError: "ext-proc"},
		{name: "template uses disabled ext-proc port", customPort: 9002, disableEnvoyExtProc: true},
		{name: "shared-zero", controlPort: 8080, memberlistBindPort: 7946},
		{name: "shared-control-listener", metricsPort: 8080, controlPort: 8080, memberlistBindPort: 7946},
		{name: "min-valid", metricsPort: 1, controlPort: 8080, memberlistBindPort: 7946},
		{name: "max-valid", metricsPort: 65535, controlPort: 8080, memberlistBindPort: 7946},
		{name: "negative", metricsPort: -1, controlPort: 8080, memberlistBindPort: 7946, expectError: "valid TCP port"},
		{name: "too-large", metricsPort: 65536, controlPort: 8080, memberlistBindPort: 7946, expectError: "valid TCP port"},
		{name: "matches-default-memberlist-port", metricsPort: 7946, controlPort: 8080, memberlistBindPort: 7946, expectError: "must differ from --memberlist-bind-port"},
		{name: "matches-custom-memberlist-port", metricsPort: 9000, controlPort: 8080, memberlistBindPort: 9000, expectError: "must differ from --memberlist-bind-port"},
		{name: "matches-normalized-default-memberlist-port", metricsPort: 7946, controlPort: 8080, memberlistBindPort: 0, expectError: "must differ from --memberlist-bind-port"},
		{name: "memberlist exceeds port range", controlPort: 8080, memberlistBindPort: 65536, expectError: "--memberlist-bind-port"},
		{name: "memberlist overlaps route refresh", controlPort: 8080, memberlistBindPort: 7789, expectError: "route refresh"},
		{name: "memberlist overlaps control listener", controlPort: 8080, memberlistBindPort: 8080, expectError: "--port"},
		{name: "memberlist overlaps ext-proc", controlPort: 8080, memberlistBindPort: 9002, expectError: "ext-proc"},
		{name: "disabled ext-proc releases its port", controlPort: 8080, memberlistBindPort: 9002, disableEnvoyExtProc: true},
		{name: "route refresh still runs with ext-proc disabled", controlPort: 8080, memberlistBindPort: 7789, disableEnvoyExtProc: true, expectError: "route refresh"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateListenerPorts(tc.metricsPort, tc.customPort, tc.controlPort, tc.memberlistBindPort, tc.disableEnvoyExtProc, !tc.disableAuth)
			if tc.expectError == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.expectError)
		})
	}
}
