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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	testutils "github.com/openkruise/agents/test/utils"
)

func withTagAnnotation(tags string, conditions ...metav1.Condition) func(*v1alpha1.SandboxTemplate) {
	return func(v *v1alpha1.SandboxTemplate) {
		v.Annotations = map[string]string{sandboxtemplate.TemplateTagsAnnotation: tags}
		if len(conditions) > 0 {
			v.Status.Conditions = conditions
		}
	}
}

func TestTemplateTagRoutes(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	// The Draft contributes tags to the listing before a Ready Build exists.
	w := serveTemplateRequest(sc.mux, http.MethodPost, "/v3/templates", `{"name":" APP : Draft ","memoryMB":128,"tags":[" V2 "," DEFAULT ","v2"]}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	var draft models.TemplateRequestResponseV3
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &draft))
	assert.Equal(t, "app", draft.TemplateID)
	assert.Equal(t, []string{"default", "draft", "v2"}, draft.Tags)
	exists, err := sc.TemplateTagExists(NewRequest(t, map[string]string{"tag": "default"}, nil, map[string]string{"templateID": "app"}, adminTestUser()))
	require.Nil(t, err)
	assert.False(t, exists.Body.Exists)

	finished := metav1.NewTime(time.Unix(150, 0))
	ready := metav1.Condition{Type: v1alpha1.SandboxTemplateConditionBuildReady, Status: metav1.ConditionTrue, LastTransitionTime: finished}
	newCatalogFixture(t, c, "sandbox-system", "app", testutils.TemplateBuildID(0), v1alpha1.SandboxTemplatePhaseReady, 100,
		withTagAnnotation(`{"v1":"2026-12-08T10:00:00Z"}`, ready))

	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		request := func(method, path, body string, code int, dest any) {
			t.Helper()
			w := serveTemplateRequest(sc.mux, method, prefix+"/templates/"+path, body)
			require.Equal(t, code, w.Code, "%s %s: %s", method, path, w.Body.String())
			if dest != nil {
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), dest))
			} else {
				require.Empty(t, w.Body.Bytes())
			}
		}
		var assigned models.AssignedTemplateTags
		request(http.MethodPost, "tags", `{"target":" App : V1 ","tags":[" PROD ","prod"]}`, 201, &assigned)
		assert.Equal(t, testutils.TemplateBuildID(0), assigned.BuildID)
		assert.Equal(t, []string{"prod"}, assigned.Tags)
		var tags []models.TemplateTag
		request(http.MethodGet, "app/tags", "", 200, &tags)
		require.Len(t, tags, 5)
		for i, tag := range []string{"default", "draft", "prod", "v1", "v2"} {
			assert.Equal(t, tag, tags[i].Tag)
		}
		var groups models.TemplateTagGroupsResponse
		request(http.MethodGet, "app/tags/groups", "", 200, &groups)
		require.Len(t, groups.Tags, 3)
		assert.Equal(t, "prod", groups.Tags[0].Tag)
		require.Len(t, groups.Tags[0].Assignments, 1)
		assignment := groups.Tags[0].Assignments[0]
		assert.Equal(t, testutils.TemplateBuildID(0), assignment.BuildID)
		require.NotNil(t, assignment.BuildFinishedAt)
		assert.True(t, finished.Time.Equal(*assignment.BuildFinishedAt))
		request(http.MethodGet, "app/tags/groups?search=%20PRO%20", "", 200, &groups)
		require.Len(t, groups.Tags, 1)
		assert.Equal(t, "prod", groups.Tags[0].Tag)
		var count models.TemplateTagsCountResponse
		request(http.MethodGet, "app/tags/count", "", 200, &count)
		assert.Equal(t, 3, count.Total)
		var exists models.TemplateTagExistsResponse
		request(http.MethodGet, "%20APP%20/tags/exists?tag=default", "", 200, &exists)
		assert.True(t, exists.Exists)
		var defaults models.TemplateTagAssignmentsResponse
		request(http.MethodGet, "app/tags/default/assignments", "", 200, &defaults)
		require.Len(t, defaults.Data, 1)
		assert.Equal(t, testutils.TemplateBuildID(0), defaults.Data[0].BuildID)
		request(http.MethodGet, "app/tags/exists?tag=draft", "", 200, &exists)
		assert.Equal(t, "draft", exists.NormalizedTag)
		assert.False(t, exists.Exists)
		request(http.MethodGet, "app/tags/exists?tag=%20PROD%20", "", 200, &exists)
		assert.True(t, exists.Exists)
		assert.Equal(t, "prod", exists.NormalizedTag)
		var page models.TemplateTagAssignmentsResponse
		request(http.MethodGet, "app/tags/%20PROD%20/assignments", "", 200, &page)
		require.Len(t, page.Data, 1)
		assert.NotEmpty(t, page.Data[0].AssignmentID)
		assert.Equal(t, assignment, page.Data[0])
		request(http.MethodDelete, "tags", `{"name":" APP ","tags":[" PROD "]}`, 204, nil)
		request(http.MethodGet, "app/tags/exists?tag=prod", "", 200, &exists)
		assert.False(t, exists.Exists)
	}
}

func TestTemplateTagRollback(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	old := newCatalogFixture(t, c, "sandbox-system", "app", testutils.TemplateBuildID(0), v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	newCatalogFixture(t, c, old.Namespace, "app", testutils.TemplateBuildID(1), v1alpha1.SandboxTemplatePhaseReady, 200, nil)
	user := adminTestUser()
	for _, id := range []string{testutils.TemplateBuildID(0), testutils.TemplateBuildID(1), testutils.TemplateBuildID(0)} {
		req := NewRequest(t, nil, map[string]any{"target": "app:" + id, "tags": []string{"stable"}}, nil, user)
		assigned, err := sc.AssignTemplateTags(req)
		require.Nil(t, err)
		assert.Equal(t, id, assigned.Body.BuildID)
		tagList, err := sc.ListTemplateTags(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, user))
		require.Nil(t, err)
		require.Len(t, tagList.Body, 2)
		assert.Equal(t, "default", tagList.Body[0].Tag)
		assert.Equal(t, testutils.TemplateBuildID(1), tagList.Body[0].BuildID)
		assert.Equal(t, id, tagList.Body[1].BuildID)
		for _, ref := range []string{"app:stable", "app:" + id, id} {
			details, err := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": ref}, user))
			require.Nil(t, err)
			assert.Equal(t, id, details.Body.BuildID, ref)
		}
	}
	for _, ref := range []string{"other:" + testutils.TemplateBuildID(0), "app:" + testutils.TemplateBuildID(2)} {
		_, err := sc.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{TemplateID: ref}, nil, user))
		assertTemplateError(t, err, http.StatusBadRequest)
	}
}

func TestTemplateTagErrors(t *testing.T) {
	sc, _ := setupTemplateAPI(t)
	for _, body := range []string{
		`{"name":"app:550e8400-e29b-41d4-a716-446655440000"}`,
		`{"name":"app","tags":[" 550E8400E29B41D4A716446655440000 "]}`,
	} {
		w := serveTemplateRequest(sc.mux, http.MethodPost, "/v3/templates", body)
		assert.Equal(t, http.StatusBadRequest, w.Code, body)
	}
	for _, tt := range []struct {
		method, path, body string
		status             int
	}{
		{"POST", "tags", "{", 400},
		{"POST", "tags", `{"target":"app","tags":["prod","0192d399-0496-7a43-bf08-0c0e78650d27"]}`, 400},
		{"DELETE", "tags", `{"name":"app","tags":["550e8400e29b41d4a716446655440000"]}`, 400},
		{"DELETE", "tags", "{", 400},
		{"DELETE", "tags", `{"tags":["prod"]}`, 400},
		{"DELETE", "tags", `{"name":"app","tags":[""]}`, 400},
		{"DELETE", "tags", `{"name":"app","tags":[]}`, 400},
		{"POST", "tags", `{"target":"app:v1","tags":["default"]}`, 400},
		{"POST", "tags", `{"target":"app:v1","tags":["v1",""]}`, 400},
		{"POST", "tags", `{"target":"tags:v1","tags":["prod"]}`, 400},
		{"DELETE", "tags", `{"name":"app:v1","tags":["prod"]}`, 400},
		{"DELETE", "tags", `{"name":"app","tags":["default"]}`, 400},
		{"DELETE", "tags", `{"name":"app","tags":["stable"," DeFaUlT "]}`, 400},
		{"POST", "tags", `{"target":"app","tags":["re lease"]}`, 400},
		{"DELETE", "tags", `{"name":"app","tags":["v1"]}`, 404},
		{"POST", "tags", `{"target":"app:missing","tags":["prod"]}`, 404},
		{"GET", "app/extra", "", 404},
	} {
		w := serveTemplateRequest(sc.mux, tt.method, "/templates/"+tt.path, tt.body)
		assert.Equal(t, tt.status, w.Code, "%s %s %s", tt.method, tt.path, tt.body)
	}
	for _, path := range []string{"tags", "tags/groups", "tags/count", "tags/exists?tag=v1", "tags/v1/assignments"} {
		w := serveTemplateRequest(sc.mux, http.MethodGet, "/templates/app/"+path, "")
		assert.Equal(t, http.StatusNotFound, w.Code, path)
		w = serveTemplateRequest(sc.mux, http.MethodGet, "/templates/app:/"+path, "")
		assert.Equal(t, http.StatusBadRequest, w.Code, path)
	}
}

func TestTemplateTagGroupsPaging(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	for index, tag := range []string{"alpha", "beta", "gamma", "delta", "epsilon"} {
		// alpha and beta share a timestamp; latest sorts break ties by name.
		hour := 10 + max(0, index-1)
		newCatalogFixture(t, c, "sandbox-system", "app", testutils.TemplateBuildID(index), v1alpha1.SandboxTemplatePhaseReady, int64(100+index),
			withTagAnnotation(fmt.Sprintf(`{"%s":"2026-12-08T%d:00:00Z"}`, tag, hour)))
	}
	for _, tt := range []struct {
		sort string
		want []string
	}{
		{"name_asc", []string{"alpha", "beta", "default", "delta", "epsilon", "gamma"}},
		{"name_desc", []string{"gamma", "epsilon", "delta", "default", "beta", "alpha"}},
		{"latest_asc", []string{"default", "alpha", "beta", "gamma", "delta", "epsilon"}},
		{"latest_desc", []string{"epsilon", "delta", "gamma", "alpha", "beta", "default"}},
	} {
		t.Run(tt.sort, func(t *testing.T) {
			query := map[string]string{"tagsLimit": "2", "assignmentLimit": "1", "sort": tt.sort}
			var tags []string
			for page := range 3 {
				resp, err := sc.ListTemplateTagGroups(NewRequest(t, query, nil, map[string]string{"templateID": "app"}, adminTestUser()))
				require.Nil(t, err)
				require.Len(t, resp.Body.Tags, 2)
				for _, group := range resp.Body.Tags {
					require.Len(t, group.Assignments, 1)
					assert.Equal(t, group.Tag == defaultTag, group.HasMore)
					tags = append(tags, group.Tag)
				}
				if page == 2 {
					require.Nil(t, resp.Body.NextCursor)
				} else {
					require.NotNil(t, resp.Body.NextCursor)
					query["tagsCursor"] = *resp.Body.NextCursor
				}
			}
			assert.Equal(t, tt.want, tags)
		})
	}

	resp, err := sc.ListTemplateTagGroups(NewRequest(t, map[string]string{"search": "delta"}, nil, map[string]string{"templateID": "app"}, adminTestUser()))
	require.Nil(t, err)
	require.Len(t, resp.Body.Tags, 1)
	assert.Equal(t, "delta", resp.Body.Tags[0].Tag)
}

func TestTemplateTagQueryValidation(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	newCatalogFixture(t, c, "sandbox-system", "app", testutils.TemplateBuildID(0), v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	search := "/templates/app/tags/groups?search=%20" + strings.Repeat("A", 64)
	w := serveTemplateRequest(sc.mux, http.MethodGet, search+"%20", "")
	assert.Equal(t, http.StatusOK, w.Code)
	w = serveTemplateRequest(sc.mux, http.MethodGet, search+"A", "")
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "64 characters")

	for path, queries := range map[string][]string{
		"groups": {"sort=unknown", "search=bad%2B", "tagsLimit=0", "tagsLimit=101", "tagsLimit=no",
			"assignmentLimit=0", "assignmentLimit=26", "tagsCursor=latest_desc|notatime|v1", "tagsCursor=name_asc|2026-12-08T10:00:00Z|v1",
			"tagsCursor=latest_desc|2026-12-08T10:00:00Z|", "other=1", "tagsLimit=1&tagsLimit=2"},
		"v1/assignments": {"limit=0", "limit=101", "limit=no", "cursor=notatime|id", "cursor=2026-12-08T10:00:00Z|", "other=1", "cursor=a|b&cursor=c|d"},
		"exists":         {"", "tag=", "tag=%20", "tag=bad%2B", "tag=v1&tag=v1", "other=1"},
	} {
		for _, q := range queries {
			w := serveTemplateRequest(sc.mux, http.MethodGet, "/templates/app/tags/"+path+"?"+q, "")
			assert.Equal(t, 400, w.Code, "%s?%s", path, q)
		}
	}
}

func TestTemplateTagAssignmentsPaging(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	// A tie across page boundaries uses descending assignment ID.
	for i, hour := range []int{10, 10, 11} {
		newCatalogFixture(t, c, "sandbox-system", "app", testutils.TemplateBuildID(i), v1alpha1.SandboxTemplatePhaseReady, int64(100+i),
			withTagAnnotation(fmt.Sprintf(`{"v1":"2026-12-08T%d:00:00Z"}`, hour)))
	}
	page := func(cursor string) models.TemplateTagAssignmentsResponse {
		query := map[string]string{"limit": "2", "cursor": cursor}
		resp, err := sc.ListTemplateTagAssignments(NewRequest(t, query, nil, map[string]string{"templateID": "app", "tag": "v1"}, adminTestUser()))
		require.Nil(t, err)
		return resp.Body
	}
	first := page("")
	require.Len(t, first.Data, 2)
	require.NotNil(t, first.NextCursor)
	last := page(*first.NextCursor)
	require.Len(t, last.Data, 1)
	assert.Nil(t, last.NextCursor)
	assert.Equal(t, testutils.TemplateBuildID(2), first.Data[0].BuildID)
	assert.Greater(t, first.Data[1].AssignmentID, last.Data[0].AssignmentID)
	assert.NotEqual(t, first.Data[1].BuildID, last.Data[0].BuildID)
}

func TestGetTemplateByTag(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	user := adminTestUser()
	defer CreateCheckpointAndTemplateInNamespace(t, sc, Namespace, "legacy-dev", "app:dev", user.ID.String(), "box", "2026-11-21T00:00:00Z")()
	// In-place updates distinguish snapshot selection without creating an instance.
	request := models.NewSandboxRequest{TemplateID: "app:dev", Metadata: map[string]string{models.ExtensionKeyClaimWithImage: "nginx:latest"}}
	_, apiErr := sc.CreateSandbox(NewRequest(t, nil, request, nil, user))
	require.NotNil(t, apiErr)
	assert.Contains(t, apiErr.Message, "InplaceUpdate is not supported for clone")

	taggedID := testutils.TemplateBuildID(0xabcdef)
	newCatalogFixture(t, c, "sandbox-system", "app", taggedID, v1alpha1.SandboxTemplatePhaseReady, 100, withTagAnnotation(`{"v1":"2026-12-08T10:00:00Z"}`))
	newCatalogFixture(t, c, "sandbox-system", "app", testutils.TemplateBuildID(1), v1alpha1.SandboxTemplatePhaseReady, 200, nil)

	// Once the group exists, a missing tag must not silently restore the old checkpoint.
	_, apiErr = sc.CreateSandbox(NewRequest(t, nil, request, nil, user))
	assertTemplateError(t, apiErr, http.StatusBadRequest)
	assert.Contains(t, apiErr.Message, "tag dev has no Ready build")

	// A second colon belongs to a legacy ID. Do not turn it into a tagged Build.
	request.TemplateID = "app:v1:default"
	defer CreateCheckpointAndTemplateInNamespace(t, sc, Namespace, "legacy-v1", request.TemplateID, user.ID.String(), "box", "2026-11-21T00:00:00Z")()
	_, apiErr = sc.CreateSandbox(NewRequest(t, nil, request, nil, user))
	require.NotNil(t, apiErr)
	assert.Contains(t, apiErr.Message, "InplaceUpdate is not supported for clone")

	details, err := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app: V1 "}, user))
	require.Nil(t, err)
	require.Len(t, details.Body.Builds, 1)
	assert.Equal(t, taggedID, details.Body.Builds[0].BuildID)
	assert.Equal(t, "app", details.Body.TemplateID)

	_, err = sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app:missing"}, user))
	assertTemplateError(t, err, http.StatusNotFound)

	for _, tag := range []string{" V1 ", strings.ToUpper(taggedID)} {
		existence, err := sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app:" + tag}, user))
		require.Nil(t, err)
		assert.Equal(t, 200, existence.Code)
		assert.Equal(t, "app", existence.Body.TemplateID)
	}
	_, err = sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app:missing"}, user))
	assertTemplateError(t, err, http.StatusNotFound)
}
