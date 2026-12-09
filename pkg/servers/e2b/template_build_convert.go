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
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"path"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
)

// convertedBuild is the protocol-neutral recipe submitted to Manager. Image
// is always non-empty.
type convertedBuild struct {
	Image        string
	BuildOptions agentsv1alpha1.SandboxTemplateBuildOptions
}

// buildCursor is the effective WORKDIR, USER, and ENV context of the E2B DSL.
// Every generated command receives a private snapshot of this context.
type buildCursor struct {
	user string
	cwd  string
	env  map[string]string
}

func badRequest(format string, a ...any) *web.ApiError {
	return &web.ApiError{Code: http.StatusBadRequest, Message: fmt.Sprintf(format, a...)}
}

// convertBuildRecipe folds the E2B Template DSL into self-contained commands.
// The API layer owns this protocol conversion; Manager receives neither E2B
// wire models nor implicit WORKDIR, USER, or ENV cursor state.
func convertBuildRecipe(req models.TemplateBuildStartV2) (*convertedBuild, *web.ApiError) {
	// A JSON null marshals to the literal bytes "null", which semantically
	// means absent for SDK bindings that serialize every field.
	if len(req.FromImageRegistry) != 0 && !bytes.Equal(bytes.TrimSpace(req.FromImageRegistry), []byte("null")) {
		return nil, badRequest("fromImageRegistry is not supported")
	}

	image, apiErr := convertBuildBase(req.FromImage, req.FromTemplate)
	if apiErr != nil {
		return nil, apiErr
	}

	if req.StartCmd != nil {
		return nil, badRequest("startCmd is not supported")
	}
	if req.ReadyCmd != nil {
		return nil, badRequest("readyCmd is not supported")
	}

	converted := &convertedBuild{Image: image}
	cursor := &buildCursor{env: map[string]string{}}
	expandedBytes := 0
	for i, step := range req.Steps {
		switch step.Type {
		case "RUN":
			if len(step.Args) < 1 || strings.TrimSpace(step.Args[0]) == "" {
				return nil, badRequest("steps[%d].args must carry a non-empty command", i)
			}
			if len(step.Args) > 2 {
				return nil, badRequest("steps[%d].args accepts at most [command, user]", i)
			}
			user := cursor.user
			if len(step.Args) == 2 {
				if strings.TrimSpace(step.Args[1]) == "" {
					return nil, badRequest("steps[%d].args user must not be empty", i)
				}
				user = step.Args[1]
			}
			expandedBytes += len(step.Args[0]) + len(user) + len(cursor.cwd)
			for key, value := range cursor.env {
				expandedBytes += len(key) + len(value)
			}
			if expandedBytes > maxTemplateRequestBytes {
				return nil, badRequest("expanded build input exceeds the size limit")
			}
			converted.BuildOptions.Steps = append(converted.BuildOptions.Steps, agentsv1alpha1.TemplateBuildStep{Command: ptr.To(cursor.command(step.Args[0], user))})
		case "COPY":
			if len(step.Args) < 2 || len(step.Args) > 4 {
				return nil, badRequest("steps[%d].args must carry [relative source, destination, user?, octal mode?]", i)
			}
			if !validCopySource(step.Args[0]) || step.Args[1] == "" {
				return nil, badRequest("steps[%d].args must carry [relative source, destination, user?, octal mode?]", i)
			}
			if !sandboxtemplate.ValidFilesHash(step.FilesHash) {
				return nil, badRequest("steps[%d].filesHash must contain 64 lowercase hexadecimal characters", i)
			}
			user := cursor.user
			if len(step.Args) >= 3 && step.Args[2] != "" {
				user = step.Args[2]
			}
			dest := step.Args[1]
			if !path.IsAbs(dest) {
				dest = path.Join("/", cursor.cwd, dest)
				if strings.HasSuffix(step.Args[1], "/") && !strings.HasSuffix(dest, "/") {
					dest += "/"
				}
			}
			copy := &agentsv1alpha1.TemplateBuildCopy{Src: step.Args[0], Dest: dest, User: user, FilesHash: step.FilesHash}
			if len(step.Args) == 4 && step.Args[3] != "" {
				mode, err := strconv.ParseUint(step.Args[3], 8, 12)
				if err != nil {
					return nil, badRequest("steps[%d].args mode must be an octal permission value", i)
				}
				copy.Mode = ptr.To(int32(mode))
			}
			expandedBytes += len(copy.Src) + len(copy.Dest) + len(copy.User) + len(copy.FilesHash)
			if expandedBytes > maxTemplateRequestBytes {
				return nil, badRequest("expanded build input exceeds the size limit")
			}
			converted.BuildOptions.Steps = append(converted.BuildOptions.Steps, agentsv1alpha1.TemplateBuildStep{Copy: copy})
		case "WORKDIR":
			if len(step.Args) != 1 || !path.IsAbs(step.Args[0]) {
				return nil, badRequest("steps[%d].args must carry one absolute path", i)
			}
			cursor.cwd = step.Args[0]
		case "USER":
			if len(step.Args) != 1 || strings.TrimSpace(step.Args[0]) == "" {
				return nil, badRequest("steps[%d].args must carry a non-empty user", i)
			}
			cursor.user = step.Args[0]
		case "ENV":
			if len(step.Args)%2 != 0 {
				return nil, badRequest("steps[%d].args must be key/value pairs", i)
			}
			for j := 0; j < len(step.Args); j += 2 {
				if len(validation.IsEnvVarName(step.Args[j])) > 0 {
					return nil, badRequest("steps[%d].args contains an invalid environment key", i)
				}
				cursor.env[step.Args[j]] = step.Args[j+1]
			}
		default:
			return nil, badRequest("steps[%d].type %q is not supported", i, step.Type)
		}
	}

	data, err := json.Marshal(converted)
	if err != nil {
		return nil, badRequest("cannot encode build input: %v", err)
	}
	if len(data) > maxTemplateRequestBytes {
		return nil, badRequest("expanded build input exceeds the size limit")
	}
	return converted, nil
}

// validCopySource confines COPY sources to the uploaded context.
func validCopySource(src string) bool {
	return src != "" && !path.IsAbs(src) && !strings.HasPrefix(path.Clean(src)+"/", "../")
}

func convertBuildBase(fromImage, fromTemplate *string) (string, *web.ApiError) {
	if fromTemplate != nil {
		return "", badRequest("fromTemplate is not supported")
	}
	if fromImage == nil {
		return "", badRequest("fromImage is required")
	}
	if strings.TrimSpace(*fromImage) == "" {
		return "", badRequest("fromImage must not be empty")
	}
	return *fromImage, nil
}

func (c *buildCursor) command(command, user string) agentsv1alpha1.TemplateBuildCommand {
	folded := agentsv1alpha1.TemplateBuildCommand{
		Command: command,
		User:    user,
		Cwd:     c.cwd,
	}
	if len(c.env) > 0 {
		folded.Env = maps.Clone(c.env)
	}
	return folded
}
