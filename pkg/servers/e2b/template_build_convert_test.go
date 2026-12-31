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

package e2b

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/templatebuild"
)

// Captured from e2b Python SDK 2.56.0 Template.to_json(). It pins the actual
// SDK wire shape: context setters are separate steps, list-form RUN commands
// are joined with &&, and skip_cache sets step force. start/ready commands
// are rejected at the boundary, matching the admission contract.
const sdk256ImageRecipe = `{
  "steps": [
    {"type":"WORKDIR","args":["/app"],"force":false},
    {"type":"USER","args":["root"],"force":false},
    {"type":"ENV","args":["MODE","build","PORT","8080"],"force":false},
    {"type":"RUN","args":["python -m pip install numpy && python -m pip install pandas","agent"],"force":false},
    {"type":"RUN","args":["echo forced"],"force":true}
  ],
  "force": false,
  "fromImage": "python:3.12-slim"
}`

// Captured from e2b Python SDK 2.56.0 after calling skip_cache before
// from_image. Both the whole-build force and the generated step force are
// accepted, but neither is persisted because this implementation has no
// build-step cache.
const sdk256GlobalForceRecipe = `{
  "steps": [{"type":"RUN","args":["echo hello"],"force":true}],
  "force": true,
  "fromImage": "python:3.12-slim"
}`

func TestTemplateBuildExtensionHeaderNames(t *testing.T) {
	assert.Equal(t, "x-e2b-kruise-auto-warm", models.ExtensionHeaderAutoWarm)
	assert.Equal(t, "x-e2b-kruise-warmpool-size", models.ExtensionHeaderWarmPoolSize)
}

func TestConvertBuildRecipeSDK256WireFixture(t *testing.T) {
	tests := []struct {
		name     string
		fixture  string
		expected *convertedBuild
		check    func(t *testing.T, request models.TemplateBuildStartV2)
	}{
		{
			name:    "from image recipe",
			fixture: sdk256ImageRecipe,
			expected: &convertedBuild{
				Image: "python:3.12-slim",
				Steps: expectedBuildSteps(
					workdirCommand("/app", "root"),
					templatebuild.Command{
						Command: "python -m pip install numpy && python -m pip install pandas",
						User:    "agent",
						Cwd:     "/app",
						Env:     map[string]string{"MODE": "build", "PORT": "8080"},
					},
					templatebuild.Command{
						Command: "echo forced",
						User:    "root",
						Cwd:     "/app",
						Env:     map[string]string{"MODE": "build", "PORT": "8080"},
					},
				),
			},
			check: func(t *testing.T, request models.TemplateBuildStartV2) {
				require.Len(t, request.Steps, 5)
				assert.False(t, request.Steps[3].Force)
				assert.True(t, request.Steps[4].Force)
			},
		},
		{
			name:    "global force recipe",
			fixture: sdk256GlobalForceRecipe,
			expected: &convertedBuild{
				Image: "python:3.12-slim",
				Steps: expectedBuildSteps(templatebuild.Command{Command: "echo hello"}),
			},
			check: func(t *testing.T, request models.TemplateBuildStartV2) {
				assert.True(t, request.Force)
				require.Len(t, request.Steps, 1)
				assert.True(t, request.Steps[0].Force)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var request models.TemplateBuildStartV2
			require.NoError(t, json.Unmarshal([]byte(tt.fixture), &request))
			if tt.check != nil {
				tt.check(t, request)
			}

			converted, apiErr := convertBuildRecipe(request)
			require.Nil(t, apiErr)
			assert.Equal(t, tt.expected, converted)
		})
	}
}

func TestTemplateBuildStartV2TreatsRegistryNullAsAbsent(t *testing.T) {
	var request models.TemplateBuildStartV2
	require.NoError(t, json.Unmarshal([]byte(`{"fromImage":"image","fromImageRegistry":null}`), &request))
	assert.Equal(t, json.RawMessage("null"), request.FromImageRegistry)

	converted, apiErr := convertBuildRecipe(request)
	require.Nil(t, apiErr)
	assert.Equal(t, &convertedBuild{Image: "image"}, converted)

	request.FromImageRegistry = json.RawMessage(` null `)
	converted, apiErr = convertBuildRecipe(request)
	require.Nil(t, apiErr)
	assert.Equal(t, &convertedBuild{Image: "image"}, converted)
}

func TestConvertBuildRecipeFolding(t *testing.T) {
	tests := []struct {
		name     string
		request  models.TemplateBuildStartV2
		expected *convertedBuild
	}{
		{
			name: "RUN snapshots the current context and locally overrides user",
			request: models.TemplateBuildStartV2{
				FromImage: strPtr("example/runtime@sha256:abc"),
				Steps: []models.TemplateStep{
					{Type: "WORKDIR", Args: []string{"/workspace"}},
					{Type: "USER", Args: []string{"agent"}},
					{Type: "ENV", Args: []string{"A", "1", "B", "2"}},
					runStep("echo default"),
					{Type: "RUN", Args: []string{"apt-get update", "root"}},
				},
			},
			expected: &convertedBuild{
				Image: "example/runtime@sha256:abc",
				Steps: expectedBuildSteps(
					workdirCommand("/workspace", "root"),
					templatebuild.Command{Command: "echo default", User: "agent", Cwd: "/workspace", Env: map[string]string{"A": "1", "B": "2"}},
					templatebuild.Command{Command: "apt-get update", User: "root", Cwd: "/workspace", Env: map[string]string{"A": "1", "B": "2"}},
				),
			},
		},
		{
			name: "ENV overwrites same-name keys and snapshots each command",
			request: models.TemplateBuildStartV2{
				FromImage: strPtr("example/runtime@sha256:abc"),
				Steps: []models.TemplateStep{
					{Type: "ENV", Args: []string{"MODE", "build"}},
					runStep("echo build"),
					{Type: "ENV", Args: []string{"MODE", "run"}},
					runStep("echo run"),
				},
			},
			expected: &convertedBuild{
				Image: "example/runtime@sha256:abc",
				Steps: expectedBuildSteps(
					templatebuild.Command{Command: "echo build", Env: map[string]string{"MODE": "build"}},
					templatebuild.Command{Command: "echo run", Env: map[string]string{"MODE": "run"}},
				),
			},
		},
		{
			name: "context after the last RUN does not reshape earlier steps",
			request: models.TemplateBuildStartV2{
				FromImage: strPtr("example/runtime@sha256:abc"),
				Steps: []models.TemplateStep{
					runStep("prepare"),
					{Type: "WORKDIR", Args: []string{"/srv"}},
					{Type: "USER", Args: []string{"agent"}},
					{Type: "ENV", Args: []string{"PORT", "8080"}},
				},
			},
			expected: &convertedBuild{
				Image: "example/runtime@sha256:abc",
				Steps: expectedBuildSteps(templatebuild.Command{Command: "prepare"}, workdirCommand("/srv", "root")),
			},
		},
		{
			name: "SDK Dockerfile defaults create the final WORKDIR",
			request: models.TemplateBuildStartV2{
				FromImage: strPtr("example/runtime@sha256:abc"),
				Steps: []models.TemplateStep{
					{Type: "USER", Args: []string{"root"}},
					{Type: "WORKDIR", Args: []string{"/"}},
					runStep("prepare"),
					{Type: "USER", Args: []string{"user"}},
					{Type: "WORKDIR", Args: []string{"/home/user"}},
				},
			},
			expected: &convertedBuild{
				Image: "example/runtime@sha256:abc",
				Steps: expectedBuildSteps(
					templatebuild.Command{Command: "prepare", User: "root", Cwd: "/"},
					workdirCommand("/home/user", "user"),
				),
			},
		},
		{
			name: "WORKDIR is created for a COPY without RUN",
			request: models.TemplateBuildStartV2{
				FromImage: strPtr("example/runtime@sha256:abc"),
				Steps: []models.TemplateStep{
					{Type: "WORKDIR", Args: []string{"/app"}},
					{Type: "COPY", Args: []string{"app.py", "."}, FilesHash: strings.Repeat("a", 64)},
				},
			},
			expected: &convertedBuild{
				Image: "example/runtime@sha256:abc",
				Steps: append(expectedBuildSteps(workdirCommand("/app", "root")),
					templatebuild.Step{Copy: &templatebuild.Copy{Src: "app.py", Dest: "/app", FilesHash: strings.Repeat("a", 64)}}),
			},
		},
		{
			name: "WORKDIR is created without any RUN or COPY",
			request: models.TemplateBuildStartV2{
				FromImage: strPtr("example/runtime@sha256:abc"),
				Steps:     []models.TemplateStep{{Type: "WORKDIR", Args: []string{"/srv"}}},
			},
			expected: &convertedBuild{
				Image: "example/runtime@sha256:abc",
				Steps: expectedBuildSteps(workdirCommand("/srv", "root")),
			},
		},
		{
			name: "root WORKDIR adds no step and other paths are cleaned",
			request: models.TemplateBuildStartV2{
				FromImage: strPtr("example/runtime@sha256:abc"),
				Steps: []models.TemplateStep{
					{Type: "WORKDIR", Args: []string{"/"}},
					{Type: "WORKDIR", Args: []string{"/missing/../app/"}},
					runStep("first"),
				},
			},
			expected: &convertedBuild{
				Image: "example/runtime@sha256:abc",
				Steps: expectedBuildSteps(workdirCommand("/app", "root"), templatebuild.Command{Command: "first", Cwd: "/app"}),
			},
		},
		{
			name: "each WORKDIR is created once for the user it was set under",
			request: models.TemplateBuildStartV2{
				FromImage: strPtr("example/runtime@sha256:abc"),
				Steps: []models.TemplateStep{
					{Type: "WORKDIR", Args: []string{"/srv"}},
					{Type: "USER", Args: []string{"agent"}},
					{Type: "WORKDIR", Args: []string{"/app"}},
					{Type: "USER", Args: []string{"other"}},
					runStep("first"),
					runStep("second"),
				},
			},
			expected: &convertedBuild{
				Image: "example/runtime@sha256:abc",
				Steps: expectedBuildSteps(
					workdirCommand("/srv", "root"),
					workdirCommand("/app", "agent"),
					templatebuild.Command{Command: "first", User: "other", Cwd: "/app"},
					templatebuild.Command{Command: "second", User: "other", Cwd: "/app"},
				),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			converted, apiErr := convertBuildRecipe(tt.request)
			require.Nil(t, apiErr)
			assert.Equal(t, tt.expected, converted)
		})
	}
}

func TestCreateWorkdirCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires /bin/bash")
	}
	for _, tt := range []struct {
		name, dir, owner string
		wantOwner        string // empty when nothing may be chowned
		wantTop          string
		wantErr          bool
	}{
		{name: "missing parents are owned too", dir: "existing/a/b", owner: "agent", wantOwner: "agent:", wantTop: "existing/a"},
		{name: "numeric user", dir: "app", owner: "1000", wantOwner: "1000:1000", wantTop: "app"},
		{name: "numeric user with empty group", dir: "app", owner: "1000:", wantOwner: "1000:1000", wantTop: "app"},
		{name: "explicit group", dir: "app", owner: "agent:staff", wantOwner: "agent:staff", wantTop: "app"},
		{name: "quoted path", dir: "it's $HOME", owner: "agent", wantOwner: "agent:", wantTop: "it's $HOME"},
		{name: "newline at the end of a parent", dir: "new\n/app", owner: "agent", wantOwner: "agent:", wantTop: "new\n"},
		{name: "existing directory keeps its owner", dir: "existing", owner: "agent"},
		{name: "path is a file", dir: "file", owner: "agent", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "existing"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "file"), nil, 0600))
			dir := filepath.Join(root, tt.dir)
			// chown is stubbed so ownership is asserted without privileges.
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", "chown() { printf 'CHOWN %s\\n' \"$*\"; }\n"+createWorkdirCommand)
			cmd.Env = append(os.Environ(), "WORKDIR="+dir, "WORKDIR_OWNER="+tt.owner)
			output, err := cmd.CombinedOutput()
			if tt.wantErr {
				require.Error(t, err)
				assert.NotContains(t, string(output), "CHOWN")
				return
			}
			require.NoError(t, err, string(output))
			assert.DirExists(t, dir)
			want := ""
			if tt.wantOwner != "" {
				want = fmt.Sprintf("CHOWN -R -- %s %s\n", tt.wantOwner, filepath.Join(root, tt.wantTop))
			}
			assert.Equal(t, want, string(output))
		})
	}
}

func TestConvertBuildRecipeCopiesCommandEnvironment(t *testing.T) {
	request := models.TemplateBuildStartV2{
		FromImage: strPtr("image"),
		Steps: []models.TemplateStep{
			{Type: "ENV", Args: []string{"MODE", "build"}},
			runStep("first"),
			runStep("second"),
		},
	}
	converted, apiErr := convertBuildRecipe(request)
	require.Nil(t, apiErr)

	converted.Steps[0].Command.Env["MODE"] = "changed"
	assert.Equal(t, "build", converted.Steps[1].Command.Env["MODE"])
}

func TestConvertBuildRecipeRejects(t *testing.T) {
	valid := func(mutate func(*models.TemplateBuildStartV2)) models.TemplateBuildStartV2 {
		request := models.TemplateBuildStartV2{
			FromImage: strPtr("example/runtime@sha256:abc"),
			Steps:     []models.TemplateStep{runStep("echo hello")},
		}
		mutate(&request)
		return request
	}

	tests := []struct {
		name        string
		request     models.TemplateBuildStartV2
		wantMessage string
	}{
		{
			name:        "fromImage is required",
			request:     models.TemplateBuildStartV2{},
			wantMessage: "fromImage is required",
		},
		{
			name:        "fromImage must not be empty",
			request:     models.TemplateBuildStartV2{FromImage: strPtr(" ")},
			wantMessage: "fromImage must not be empty",
		},
		{
			name:        "fromTemplate is not supported",
			request:     models.TemplateBuildStartV2{FromTemplate: strPtr("python-base")},
			wantMessage: "fromTemplate is not supported",
		},
		{
			name:        "empty fromTemplate is not supported",
			request:     models.TemplateBuildStartV2{FromTemplate: strPtr("")},
			wantMessage: "fromTemplate is not supported",
		},
		{
			name: "fromImageRegistry is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.FromImageRegistry = json.RawMessage(`{"type":"general"}`)
			}),
			wantMessage: "fromImageRegistry",
		},
		{
			name: "COPY without files hash is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "COPY", Args: []string{"src", "dst"}}}
			}),
			wantMessage: "filesHash",
		},
		{
			name: "ADD is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "ADD", Args: []string{"src", "dst"}}}
			}),
			wantMessage: `type "ADD" is not supported`,
		},
		{
			name: "unknown step type is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "ARG", Args: []string{"x"}}}
			}),
			wantMessage: `type "ARG" is not supported`,
		},
		{
			name: "relative WORKDIR is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "WORKDIR", Args: []string{"app"}}}
			}),
			wantMessage: "absolute path",
		},
		{
			name: "WORKDIR without args is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "WORKDIR"}}
			}),
			wantMessage: "absolute path",
		},
		{
			// The unsupported last step proves the limit applies while folding,
			// before the expanded steps are encoded.
			name: "WORKDIR steps count against the expanded size limit",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "USER", Args: []string{strings.Repeat("u", maxTemplateRequestBytes/4)}}}
				for range 5 {
					r.Steps = append(r.Steps, models.TemplateStep{Type: "WORKDIR", Args: []string{"/app"}})
				}
				r.Steps = append(r.Steps, models.TemplateStep{Type: "ADD"})
			}),
			wantMessage: "exceeds the size limit",
		},
		{
			name: "USER without a value is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "USER", Args: []string{" "}}}
			}),
			wantMessage: "non-empty user",
		},
		{
			name: "odd ENV args are rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "ENV", Args: []string{"KEY"}}}
			}),
			wantMessage: "key/value pairs",
		},
		{
			name: "RUN without a command is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "RUN"}}
			}),
			wantMessage: "non-empty command",
		},
		{
			name: "RUN with a blank command is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "RUN", Args: []string{" "}}}
			}),
			wantMessage: "non-empty command",
		},
		{
			name: "RUN with extra args is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "RUN", Args: []string{"echo", "user", "extra"}}}
			}),
			wantMessage: "at most",
		},
		{
			name: "RUN with a blank user override is rejected",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.Steps = []models.TemplateStep{{Type: "RUN", Args: []string{"echo", " "}}}
			}),
			wantMessage: "user must not be empty",
		},
		{
			name: "startCmd is not supported",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.StartCmd = strPtr("python server.py")
			}),
			wantMessage: "startCmd is not supported",
		},
		{
			name: "readyCmd is not supported",
			request: valid(func(r *models.TemplateBuildStartV2) {
				r.ReadyCmd = strPtr("curl -f localhost:8080/health")
			}),
			wantMessage: "readyCmd is not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			converted, apiErr := convertBuildRecipe(tt.request)
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, tt.wantMessage)
			assert.Nil(t, converted)
		})
	}
}

func expectedBuildSteps(commands ...templatebuild.Command) []templatebuild.Step {
	steps := make([]templatebuild.Step, len(commands))
	for i := range commands {
		steps[i].Command = &commands[i]
	}
	return steps
}

func workdirCommand(dir, owner string) templatebuild.Command {
	return templatebuild.Command{
		Command: createWorkdirCommand,
		User:    "root",
		Cwd:     "/",
		Env:     map[string]string{"WORKDIR": dir, "WORKDIR_OWNER": owner},
	}
}

func runStep(command string) models.TemplateStep {
	return models.TemplateStep{Type: "RUN", Args: []string{command}}
}

func strPtr(value string) *string { return &value }

func TestBuildRecipeUploadCopy(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name           string
		args           []string
		cwd, user      string
		dest, copyUser string
		mode           *int32
		invalid        bool
	}{
		{name: "relative at root", args: []string{"src", "sub"}, dest: "/sub"},
		{name: "current directory", args: []string{"src", "."}, cwd: "/app", dest: "/app"},
		{name: "relative trailing slash", args: []string{"src", "sub/"}, cwd: "/app", dest: "/app/sub/"},
		{name: "absolute trailing slash", args: []string{"src", "/app/"}, dest: "/app/"},
		{name: "root destination", args: []string{"src", "/"}, dest: "/"},
		{name: "root relative slash", args: []string{"src", "./"}, dest: "/"},
		{name: "parent destination", args: []string{"src", "../out/"}, cwd: "/app", dest: "/out/"},
		{name: "user cursor", args: []string{"src", "/app"}, user: "agent", dest: "/app", copyUser: "agent"},
		{name: "user override", args: []string{"src", "/app", "root"}, user: "agent", dest: "/app", copyUser: "root"},
		{name: "empty user fallback", args: []string{"src", "/app", ""}, user: "agent", dest: "/app", copyUser: "agent"},
		{name: "mode zero", args: []string{"src", "/app", "", "0000"}, dest: "/app", mode: copyMode(0)},
		{name: "mode full", args: []string{"src", "/app", "root", "07777"}, dest: "/app", copyUser: "root", mode: copyMode(07777)},
		{name: "mode omitted", args: []string{"src", "/app", "", ""}, dest: "/app"},
		{name: "glob prefix", args: []string{"./src/**/*.py", "/app/"}, dest: "/app/"},
		{name: "escaping glob prefix", args: []string{"../*.py", "/app"}, invalid: true},
		{name: "empty destination", args: []string{"src", ""}, invalid: true},
		{name: "one arg", args: []string{"src"}, invalid: true},
		{name: "extra arg", args: []string{"src", "/app", "", "0755", "extra"}, invalid: true},
		{name: "invalid octal", args: []string{"src", "/app", "", "0888"}, invalid: true},
		{name: "mode out of range", args: []string{"src", "/app", "", "10000"}, invalid: true},
		{name: "negative mode", args: []string{"src", "/app", "", "-1"}, invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := models.TemplateBuildStartV2{FromImage: strPtr("busybox:1.37"), Force: true}
			if tt.cwd != "" {
				req.Steps = append(req.Steps, models.TemplateStep{Type: "WORKDIR", Args: []string{tt.cwd}})
			}
			if tt.user != "" {
				req.Steps = append(req.Steps, models.TemplateStep{Type: "USER", Args: []string{tt.user}})
			}
			req.Steps = append(req.Steps, models.TemplateStep{Type: "COPY", Args: tt.args, FilesHash: hash, Force: true, ForceUpload: true}, runStep("echo next"))
			converted, apiErr := convertBuildRecipe(req)
			if tt.invalid {
				assertTemplateError(t, apiErr, http.StatusBadRequest)
				assert.Nil(t, converted)
				return
			}
			require.Nil(t, apiErr)
			steps := converted.Steps
			if tt.cwd != "" {
				require.NotEmpty(t, steps)
				assert.Equal(t, expectedBuildSteps(workdirCommand(tt.cwd, "root")), steps[:1])
				steps = steps[1:]
			}
			require.Len(t, steps, 2)
			assert.Equal(t, &templatebuild.Copy{Src: tt.args[0], Dest: tt.dest, User: tt.copyUser, FilesHash: hash, Mode: tt.mode}, steps[0].Copy)
			assert.Equal(t, tt.user, steps[1].Command.User, "COPY override must not change the user cursor")
		})
	}
}

func copyMode(mode int32) *int32 { return &mode }

func TestBuildRecipeUploadEnvironmentSize(t *testing.T) {
	for _, tt := range []struct {
		name, key, value string
		keys, runs       int
		invalid          bool
	}{
		{name: "many valid keys", keys: 300, runs: 2},
		{name: "empty key", key: "", value: "value", runs: 1, invalid: true},
		{name: "equals in key", key: "A=B", value: "value", runs: 1, invalid: true},
		{name: "slash in key", key: "A/B", value: "value", runs: 1, invalid: true},
		{name: "valid boundary key", key: "_A.1-B", value: "value", runs: 2},
		{name: "expanded input too large", key: "DATA", value: strings.Repeat("a", maxTemplateRequestBytes/3), runs: 4, invalid: true},
		{name: "JSON escaping expands input", key: "DATA", value: strings.Repeat("\x00", maxTemplateRequestBytes/5), runs: 1, invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{tt.key, tt.value}
			if tt.keys > 0 {
				args = nil
				for i := 0; i < tt.keys; i++ {
					args = append(args, fmt.Sprintf("KEY_%d", i), "value")
				}
			}
			req := models.TemplateBuildStartV2{FromImage: strPtr("busybox:1.37"), Steps: []models.TemplateStep{{Type: "ENV", Args: args}}}
			for i := 0; i < tt.runs; i++ {
				req.Steps = append(req.Steps, runStep("echo snapshot"))
			}
			converted, apiErr := convertBuildRecipe(req)
			if tt.invalid {
				assertTemplateError(t, apiErr, http.StatusBadRequest)
				assert.Nil(t, converted)
				return
			}
			require.Nil(t, apiErr)
			require.Len(t, converted.Steps, tt.runs)
			key := args[0]
			converted.Steps[0].Command.Env[key] = "changed"
			assert.Equal(t, args[1], converted.Steps[1].Command.Env[key])
			assert.Equal(t, args[1], req.Steps[0].Args[1])
		})
	}
}
