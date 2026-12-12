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
	_ "embed"
	"fmt"
	"path"
	"strings"

	api "github.com/openkruise/agents/api/v1alpha1"
	template "github.com/openkruise/agents/pkg/sandboxtemplate"
)

//go:embed copy_script.sh
var copyScript string

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// materializeCommand turns one COPY step into the command that runs the
// embedded copy script: five named, shell-quoted assignments (archive,
// targetPath, sourcePrefix, owner, permissions) followed by the static
// script body. User input never enters the script text itself; the
// webhook (failurePolicy: Fail) validates the COPY request before the
// spec freezes, so this layer trusts the accepted definition.
func materializeCommand(copy *api.TemplateBuildCopy) *api.TemplateBuildCommand {
	owner := copy.User
	if owner == "" {
		owner = buildRootUser
	}
	permissions := ""
	if copy.Mode != nil {
		permissions = fmt.Sprintf("%04o", *copy.Mode)
	}
	command := "archive=" + shellQuote(template.BlobPath(copy.FilesHash)) + "\n" +
		"targetPath=" + shellQuote(copy.Dest) + "\n" +
		"sourcePrefix=" + shellQuote(globPrefix(copy.Src)) + "\n" +
		"owner=" + shellQuote(owner) + "\n" +
		"permissions=" + shellQuote(permissions) + "\n" + copyScript
	return &api.TemplateBuildCommand{Command: command, User: buildRootUser, Cwd: "/"}
}

// globPrefix returns the source path prefix before the first glob segment:
// the script materializes the entire prefix directory because the uploaded
// archive already carries the selected members. A literal path is its own
// prefix.
func globPrefix(src string) string {
	segments := strings.Split(src, "/")
	for index, segment := range segments {
		if strings.ContainsAny(segment, "*?[") {
			src = strings.Join(segments[:index], "/")
			break
		}
	}
	if clean := path.Clean(src); clean != "." {
		return "/" + clean
	}
	return ""
}
