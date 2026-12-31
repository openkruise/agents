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

package commit

const (
	// AnnotationModeKey is the annotation key for commit mode selection.
	AnnotationModeKey = "agents.kruise.io/commit-mode"

	// LabelCommitName is the Commit name, written only when it fits the
	// 63-character label-value limit. Select by LabelCommitUID instead, which is
	// always present.
	LabelCommitName = "agents.kruise.io/commit-name"
	LabelCommitUID  = "agents.kruise.io/commit-uid"

	// IndexFieldCommitUID is the field index name for LabelCommitUID.
	IndexFieldCommitUID = "metadata.commit-uid"
)
