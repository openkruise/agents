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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestListSandboxes(t *testing.T) {
	templateName := "test-template"
	controller, fc, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()
	tests := []struct {
		name             string
		createRequests   []models.NewSandboxRequest // use metadata key "state" to control sandbox state, default running
		queryParams      map[string]string
		expectListed     func(sandbox *models.Sandbox) bool
		assertFirstStage bool
		expectError      *web.ApiError
	}{
		{
			name: "list by metadata",
			createRequests: []models.NewSandboxRequest{
				{
					TemplateID: templateName,
					Metadata: map[string]string{
						"testKey": "value1",
					},
				},
				{
					TemplateID: templateName,
					Metadata: map[string]string{
						"testKey": "value2",
					},
				},
			},
			queryParams: map[string]string{
				"metadata": "testKey=value1",
			},
			expectListed: func(sbx *models.Sandbox) bool {
				return sbx.Metadata["testKey"] == "value1"
			},
		},
		{
			name: "missing annotation matches empty filter while labels remain visible",
			createRequests: []models.NewSandboxRequest{
				{
					TemplateID: templateName,
					Metadata: map[string]string{
						models.E2BLabelPrefix + "stage": "production",
					},
				},
				{
					TemplateID: templateName,
					Metadata: map[string]string{
						models.E2BLabelPrefix + "stage": "production",
						"stage":                         "development",
					},
				},
			},
			queryParams:      map[string]string{"metadata": "stage="},
			assertFirstStage: true,
			expectListed: func(sbx *models.Sandbox) bool {
				return sbx.Metadata["stage"] == "production"
			},
		},
		{
			name: "list by single state",
			createRequests: []models.NewSandboxRequest{
				{
					TemplateID: templateName,
					Metadata: map[string]string{
						"state": "paused",
					},
				},
				{
					TemplateID: templateName,
					Metadata: map[string]string{
						"state": "running",
					},
				},
			},
			queryParams: map[string]string{
				"state": "running",
			},
			expectListed: func(sbx *models.Sandbox) bool {
				return sbx.Metadata["state"] == "running"
			},
		},
		{
			name: "list by multi state",
			createRequests: []models.NewSandboxRequest{
				{
					TemplateID: templateName,
					Metadata: map[string]string{
						"state": "paused",
					},
				},
				{
					TemplateID: templateName,
					Metadata: map[string]string{
						"state": "running",
					},
				},
			},
			queryParams: map[string]string{
				"state": "running,paused",
			},
			expectListed: func(sbx *models.Sandbox) bool {
				return sbx.Metadata["state"] == "running" || sbx.Metadata["state"] == "paused"
			},
		},
		{
			name: "list by illegal state",
			createRequests: []models.NewSandboxRequest{
				{
					TemplateID: templateName,
					Metadata: map[string]string{
						"state": "paused",
					},
				},
				{
					TemplateID: templateName,
					Metadata: map[string]string{
						"state": "running",
					},
				},
			},
			queryParams: map[string]string{
				"state": "foo",
			},
			expectError: &web.ApiError{
				Code: http.StatusBadRequest,
				Message: fmt.Sprintf("Only '%s' and '%s' state are supported, not: '%s'",
					models.SandboxStateRunning, models.SandboxStatePaused, "foo"),
			},
		},
		{
			name:           "limit exceeds max limit returns 400 error",
			createRequests: nil,
			queryParams: map[string]string{
				"limit": "101",
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Invalid limit: 101, must be between %d and %d", models.MinListLimit, models.MaxListLimit),
			},
		},
		{
			name:           "limit is zero returns 400 error",
			createRequests: nil,
			queryParams: map[string]string{
				"limit": "0",
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Invalid limit: 0, must be between %d and %d", models.MinListLimit, models.MaxListLimit),
			},
		},
		{
			name:           "limit is negative returns 400 error",
			createRequests: nil,
			queryParams: map[string]string{
				"limit": "-1",
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Invalid limit: -1, must be between %d and %d", models.MinListLimit, models.MaxListLimit),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanup := CreateSandboxPool(t, controller, templateName, 10)
			defer cleanup()

			var expectedListed []models.Sandbox
			var createdRequests []*http.Request
			var expectStates []string
			for _, request := range tt.createRequests {
				request.Extensions.SkipInitRuntime = true
				request.Metadata[models.ExtensionKeySkipInitRuntime] = agentsv1alpha1.True
				resp, apiError := controller.CreateSandbox(NewRequest(t, nil, request, nil, user))
				require.Nil(t, apiError)
				sandbox := resp.Body
				expectState := "running"
				if sandbox.Metadata["state"] != "" {
					expectState = sandbox.Metadata["state"]
				}
				req := NewRequest(t, nil, nil, map[string]string{
					"sandboxID": sandbox.SandboxID,
				}, user)
				if expectState == "paused" {
					pauseSandboxHelper(t, controller, fc, sandbox.SandboxID, false, false, user)
				}
				createdRequests = append(createdRequests, req)
				expectStates = append(expectStates, expectState)
			}

			for i, request := range createdRequests {
				describe, apiErr := controller.DescribeSandbox(request)
				require.Nil(t, apiErr)
				sandbox := describe.Body
				require.Equal(t, expectStates[i], sandbox.State, "sandbox %s", request.PathValue("sandboxID"))
				sandbox.EnvdAccessToken = "" // token is not listed
				if tt.expectListed != nil && tt.expectListed(sandbox) {
					expectedListed = append(expectedListed, *sandbox)
				}
			}

			resp, apiError := controller.ListSandboxes(NewRequest(t, tt.queryParams, nil, nil, user))
			if tt.expectError != nil {
				assert.NotNil(t, apiError)
				if apiError != nil {
					assert.Equal(t, tt.expectError.Code, apiError.Code)
					assert.Equal(t, tt.expectError.Message, apiError.Message)
				}
			} else {
				assert.Nil(t, apiError)
				list := resp.Body
				if tt.assertFirstStage {
					require.Len(t, list, 1)
					assert.Equal(t, createdRequests[0].PathValue("sandboxID"), list[0].SandboxID)
					assert.Equal(t, "production", list[0].Metadata["stage"])
				}
				var gotListed []models.Sandbox
				for _, sandbox := range list {
					gotListed = append(gotListed, *sandbox)
				}
				assert.ElementsMatch(t, expectedListed, gotListed)
			}
		})
	}
}

func TestParseListSandboxesRequestRejectsClaimMethodMetadata(t *testing.T) {
	claimMethod := agentsv1alpha1.LabelSandboxClaimMethod
	tests := []struct {
		name  string
		query string
	}{
		{
			name: "metadata parameter",
			query: url.Values{
				"metadata": []string{claimMethod + "=" + agentsv1alpha1.ClaimMethodColdStart},
			}.Encode(),
		},
		{
			name: "direct metadata key",
			query: url.Values{
				claimMethod: []string{agentsv1alpha1.ClaimMethodColdStart},
			}.Encode(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v2/sandboxes?"+tt.query, nil)
			_, apiErr := parseListSandboxesRequest(req)
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, "Forbidden metadata key")
		})
	}
}

func TestListSandboxesRejectsConflictingIDsBeforePagination(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()
	for _, name := range []string{"first", "second"} {
		sbx := CreateClaimedSandboxCR(t, controller, Namespace, name, "test-template", user.ID.String(), nil)
		sbx.Labels[agentsv1alpha1.LabelSandboxID] = "duplicate-id"
		require.NoError(t, fc.Update(t.Context(), sbx))
	}

	for _, tc := range []struct {
		name  string
		query map[string]string
	}{
		{name: "small page", query: map[string]string{"limit": "1"}},
		{name: "both candidates filtered out", query: map[string]string{"limit": "1", "state": "paused", "metadata": "app=missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, apiErr := controller.ListSandboxes(NewRequest(t, tc.query, nil, nil, user))
			require.NotNil(t, apiErr)
			require.Equal(t, http.StatusInternalServerError, apiErr.Code)
			require.NotContains(t, apiErr.Message, "duplicate-id")
			require.Empty(t, resp.Body)
			require.Empty(t, resp.Headers)
		})
	}
}

func TestListSandboxesSkipsReservedFailedSandbox(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	visible := CreateClaimedSandboxCR(t, controller, Namespace, "visible-sandbox", "test-template", user.ID.String(), nil)
	hidden := CreateClaimedSandboxCR(t, controller, Namespace, "reserved-failed-sandbox", "test-template", user.ID.String(), nil)
	hidden.Labels[agentsv1alpha1.LabelSandboxReservedFailed] = agentsv1alpha1.True
	require.NoError(t, fc.Update(t.Context(), hidden))

	resp, apiErr := controller.ListSandboxes(NewRequest(t, nil, nil, nil, user))

	require.Nil(t, apiErr)
	require.Len(t, resp.Body, 1)
	assert.Equal(t, fmt.Sprintf("%s--%s", visible.Namespace, visible.Name), resp.Body[0].SandboxID)
}

func TestListSnapshotsNamespaceIsolationWithSameCheckpointID(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	ownerID := uuid.New()
	teamAUser := &models.CreatedTeamAPIKey{
		ID:   ownerID,
		Key:  "team-a-key",
		Name: "team-a-user",
		Team: &models.Team{
			Name: "team-a",
		},
	}
	adminUser := &models.CreatedTeamAPIKey{
		ID:   ownerID,
		Key:  "admin-key",
		Name: "admin-user",
		Team: models.AdminTeam(),
	}
	cleanupA := CreateCheckpointAndTemplateInNamespace(t, controller, "team-a", "shared-checkpoint", "shared-checkpoint-id", ownerID.String(), "team-a-sandbox", "2024-07-01T00:00:01Z")
	defer cleanupA()
	cleanupB := CreateCheckpointAndTemplateInNamespace(t, controller, "team-b", "shared-checkpoint", "shared-checkpoint-id", ownerID.String(), "team-b-sandbox", "2024-07-01T00:00:02Z")
	defer cleanupB()

	tests := []struct {
		name        string
		user        *models.CreatedTeamAPIKey
		query       map[string]string
		expectCount int
	}{
		{
			name:        "team-a sees only team-a snapshot with colliding checkpoint id",
			user:        teamAUser,
			expectCount: 1,
		},
		{
			name:        "team-a sandboxID filter cannot see team-b snapshot",
			user:        teamAUser,
			query:       map[string]string{"sandboxID": "team-b-sandbox"},
			expectCount: 0,
		},
		{
			name:        "admin sees same checkpoint id across namespaces",
			user:        adminUser,
			expectCount: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, apiErr := controller.ListSnapshots(NewRequest(t, tt.query, nil, nil, tt.user))
			require.Nil(t, apiErr)
			require.Len(t, resp.Body, tt.expectCount)
			for _, snapshot := range resp.Body {
				assert.Equal(t, "shared-checkpoint-id", snapshot.SnapshotID)
			}
		})
	}
}

func TestListSandboxes_Pagination(t *testing.T) {
	templateName := "pagination-template"
	controller, fc, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()

	// Create SandboxSet first (similar to CreateSandboxPool but without creating sandboxes)
	tmpl := agentsv1alpha1.EmbeddedSandboxTemplate{
		Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "main",
						Image: "test-image",
					},
				},
			},
		},
	}
	sbs := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      templateName,
			Namespace: Namespace,
			UID:       types.UID(uuid.NewString()),
		},
		Spec: agentsv1alpha1.SandboxSetSpec{
			EmbeddedSandboxTemplate: tmpl,
		},
	}
	err := fc.Create(t.Context(), sbs)
	assert.NoError(t, err)
	defer func() {
		_ = fc.Delete(context.Background(), sbs)
	}()

	// Create sandboxes with different claim times
	claimTimes := []string{
		"2024-01-01T00:00:01Z",
		"2024-01-01T00:00:02Z",
		"2024-01-01T00:00:03Z",
		"2024-01-01T00:00:04Z",
		"2024-01-01T00:00:05Z",
	}
	var createdSandboxIDs []string

	now := metav1.Now()
	for i, claimTime := range claimTimes {
		sbxName := fmt.Sprintf("%s-pagination-%d", templateName, i)
		sbx := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      sbxName,
				Namespace: Namespace,
				Labels: map[string]string{
					agentsv1alpha1.LabelSandboxTemplate:  templateName,
					agentsv1alpha1.LabelSandboxIsClaimed: "true",
				},
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationClaimTime: claimTime,
					agentsv1alpha1.AnnotationOwner:     user.ID.String(),
				},
				ResourceVersion:   "",
				UID:               types.UID(uuid.NewString()),
				CreationTimestamp: now,
			},
			Spec: agentsv1alpha1.SandboxSpec{
				EmbeddedSandboxTemplate: tmpl,
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
					},
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionFalse,
					},
					{
						Type:   string(agentsv1alpha1.SandboxConditionResumed),
						Status: metav1.ConditionTrue,
					},
				},
				PodInfo: agentsv1alpha1.PodInfo{
					PodIP: "1.2.3.4",
				},
			},
		}
		CreateSandboxWithStatus(t, fc, sbx)
		createdSandboxIDs = append(createdSandboxIDs, fmt.Sprintf("%s--%s", Namespace, sbxName))
	}

	initialPage, apiError := controller.ListSandboxes(NewRequest(t, nil, nil, nil, user))
	require.Nil(t, apiError)
	require.GreaterOrEqual(t, len(initialPage.Body), len(claimTimes))

	defer func() {
		for i := range claimTimes {
			sbxName := fmt.Sprintf("%s-pagination-%d", templateName, i)
			sbx := &agentsv1alpha1.Sandbox{}
			sbx.Name = sbxName
			sbx.Namespace = Namespace
			_ = fc.Delete(context.Background(), sbx)
		}
	}()

	// pageExpectation defines the expected result for each page in pagination
	type pageExpectation struct {
		count         int   // expected count, -1 means use minCount
		minCount      int   // minimum count when count is -1
		hasNextToken  bool  // whether x-next-token should be present
		startedAtIdxs []int // indices into claimTimes to verify StartedAt
	}

	tests := []struct {
		name  string
		query map[string]string
		pages []pageExpectation // sequence of pages to verify (supports pagination chain)
	}{
		{
			name:  "first page with limit",
			query: map[string]string{"limit": "2", "order": "asc"},
			pages: []pageExpectation{
				{count: 2, hasNextToken: true, startedAtIdxs: []int{0, 1}},
			},
		},
		{
			name:  "next page with nextToken",
			query: map[string]string{"limit": "2", "order": "asc"},
			pages: []pageExpectation{
				{count: 2, hasNextToken: true, startedAtIdxs: []int{0, 1}},
				{count: 2, hasNextToken: true, startedAtIdxs: []int{2, 3}},
				{count: 1, hasNextToken: false, startedAtIdxs: []int{4}},
			},
		},
		{
			name:  "start with nextToken",
			query: map[string]string{"limit": "2", "order": "asc", "nextToken": "2024-01-01T00:00:02Z"},
			pages: []pageExpectation{
				{count: 2, hasNextToken: true, startedAtIdxs: []int{2, 3}},
			},
		},
		{
			name:  "no limit parameter returns all sandboxes",
			query: map[string]string{"order": "asc"},
			pages: []pageExpectation{
				{count: -1, minCount: len(claimTimes), hasNextToken: false},
			},
		},
		{
			name:  "default order is descending (newest first)",
			query: map[string]string{"limit": "2"},
			pages: []pageExpectation{
				{count: 2, hasNextToken: true, startedAtIdxs: []int{4, 3}},
			},
		},
		{
			name:  "explicit order=desc matches default",
			query: map[string]string{"limit": "2", "order": "desc"},
			pages: []pageExpectation{
				{count: 2, hasNextToken: true, startedAtIdxs: []int{4, 3}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var nextToken string
			for pageIdx, page := range tt.pages {
				// Build query, adding nextToken if available from previous page
				query := make(map[string]string)
				for k, v := range tt.query {
					query[k] = v
				}
				if nextToken != "" {
					query["nextToken"] = nextToken
				}

				resp, apiError := controller.ListSandboxes(NewRequest(t, query, nil, nil, user))
				assert.Nil(t, apiError, "page %d should not return error", pageIdx)

				// Verify count
				if page.count >= 0 {
					assert.Len(t, resp.Body, page.count, "page %d should have %d sandboxes", pageIdx, page.count)
				} else {
					assert.GreaterOrEqual(t, len(resp.Body), page.minCount, "page %d should have at least %d sandboxes", pageIdx, page.minCount)
				}

				// Verify x-next-token presence
				if page.hasNextToken {
					assert.NotEmpty(t, resp.Headers["x-next-token"], "page %d should have x-next-token", pageIdx)
					nextToken = resp.Headers["x-next-token"]
				} else {
					assert.Empty(t, resp.Headers, "page %d should not have x-next-token", pageIdx)
					nextToken = ""
				}

				// Verify StartedAt values if specified
				if len(page.startedAtIdxs) > 0 {
					var gotStartedAts []string
					for _, sbx := range resp.Body {
						gotStartedAts = append(gotStartedAts, sbx.StartedAt)
					}
					if tt.query["order"] == "desc" || tt.query["order"] == "" {
						reversed := make([]string, len(gotStartedAts))
						for i, v := range gotStartedAts {
							reversed[len(gotStartedAts)-1-i] = v
						}
						assert.True(t, sort.StringsAreSorted(reversed), "page %d: sandboxes should be sorted by claim time descending", pageIdx)
					} else {
						assert.True(t, sort.StringsAreSorted(gotStartedAts), "page %d: sandboxes should be sorted by claim time ascending", pageIdx)
					}
					for i, idx := range page.startedAtIdxs {
						assert.Equal(t, claimTimes[idx], gotStartedAts[i], "page %d: sandbox %d should have StartedAt=%s", pageIdx, i, claimTimes[idx])
					}
				}
			}
		})
	}
}

// TestListSandboxes_ReservedQueryParams covers the regression from #1083:
// order/template/startedAfter must be parsed as their own filters, never
// folded into Metadata (which silently empties every result).
func TestListSandboxes_ReservedQueryParams(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()

	tmpl := agentsv1alpha1.EmbeddedSandboxTemplate{
		Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "main", Image: "test-image"}},
			},
		},
	}
	newSandbox := func(name, template, claimTime string) *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: Namespace,
				Labels: map[string]string{
					agentsv1alpha1.LabelSandboxTemplate:  template,
					agentsv1alpha1.LabelSandboxIsClaimed: "true",
				},
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationClaimTime: claimTime,
					agentsv1alpha1.AnnotationOwner:     user.ID.String(),
				},
				UID:               types.UID(uuid.NewString()),
				CreationTimestamp: metav1.Now(),
			},
			Spec: agentsv1alpha1.SandboxSpec{EmbeddedSandboxTemplate: tmpl},
			Status: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{
					{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
					{Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionFalse},
					{Type: string(agentsv1alpha1.SandboxConditionResumed), Status: metav1.ConditionTrue},
				},
				PodInfo: agentsv1alpha1.PodInfo{PodIP: "1.2.3.4"},
			},
		}
	}

	sandboxes := map[string]*agentsv1alpha1.Sandbox{
		"a-old": newSandbox("reserved-a-old", "template-a", "2024-01-01T00:00:01Z"),
		"a-new": newSandbox("reserved-a-new", "template-a", "2024-01-01T00:00:03Z"),
		"b-mid": newSandbox("reserved-b-mid", "template-b", "2024-01-01T00:00:02Z"),
	}
	for _, sbx := range sandboxes {
		CreateSandboxWithStatus(t, fc, sbx)
	}
	defer func() {
		for _, sbx := range sandboxes {
			_ = fc.Delete(context.Background(), sbx)
		}
	}()

	sandboxID := func(key string) string {
		return fmt.Sprintf("%s--%s", Namespace, sandboxes[key].Name)
	}

	listIDs := func(query map[string]string) ([]string, *web.ApiError) {
		resp, apiErr := controller.ListSandboxes(NewRequest(t, query, nil, nil, user))
		if apiErr != nil {
			return nil, apiErr
		}
		var ids []string
		for _, sbx := range resp.Body {
			ids = append(ids, sbx.SandboxID)
		}
		return ids, nil
	}

	require.Eventually(t, func() bool {
		ids, apiErr := listIDs(nil)
		return apiErr == nil && len(ids) == len(sandboxes)
	}, 2*time.Second, 50*time.Millisecond, "sandboxes should be available in cache")

	t.Run("template filters to matching sandboxes only", func(t *testing.T) {
		ids, apiErr := listIDs(map[string]string{"template": "template-a"})
		require.Nil(t, apiErr)
		assert.ElementsMatch(t, []string{sandboxID("a-old"), sandboxID("a-new")}, ids)
	})

	t.Run("startedAfter excludes sandboxes claimed earlier", func(t *testing.T) {
		ids, apiErr := listIDs(map[string]string{"startedAfter": "2024-01-01T00:00:02Z"})
		require.Nil(t, apiErr)
		assert.ElementsMatch(t, []string{sandboxID("a-new"), sandboxID("b-mid")}, ids)
	})

	t.Run("template and startedAfter combine", func(t *testing.T) {
		ids, apiErr := listIDs(map[string]string{"template": "template-a", "startedAfter": "2024-01-01T00:00:02Z"})
		require.Nil(t, apiErr)
		assert.ElementsMatch(t, []string{sandboxID("a-new")}, ids)
	})

	t.Run("invalid order is rejected with 400, not an empty metadata-filtered list", func(t *testing.T) {
		_, apiErr := listIDs(map[string]string{"order": "sideways"})
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
	})

	t.Run("invalid startedAfter is rejected with 400, not an empty metadata-filtered list", func(t *testing.T) {
		_, apiErr := listIDs(map[string]string{"startedAfter": "not-a-timestamp"})
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
	})

	t.Run("order=asc vs desc reorders results", func(t *testing.T) {
		asc, apiErr := listIDs(map[string]string{"order": "asc"})
		require.Nil(t, apiErr)
		desc, apiErr := listIDs(map[string]string{"order": "desc"})
		require.Nil(t, apiErr)
		require.Len(t, asc, 3)
		require.Len(t, desc, 3)
		assert.Equal(t, sandboxID("a-old"), asc[0])
		assert.Equal(t, sandboxID("a-new"), desc[0])
	})
}

func TestListSandboxes_PaginationDuplicateClaimTime(t *testing.T) {
	tests := []struct {
		name         string
		sandboxCount int
		limit        int
		claimTime    string
		useShortIDs  bool
	}{
		{
			name:         "same claim time across page boundary",
			sandboxCount: 5,
			limit:        2,
			claimTime:    "2024-01-01T00:00:01Z",
		},
		{
			name:         "opaque short IDs across page boundary",
			sandboxCount: 5,
			limit:        2,
			claimTime:    "2024-01-01T00:00:01Z",
			useShortIDs:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			templateName := "pagination-duplicate-template"
			controller, fc, teardown := Setup(t)
			defer teardown()
			user := adminTestUser()

			tmpl := agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "main",
								Image: "test-image",
							},
						},
					},
				},
			}
			sbs := &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      templateName,
					Namespace: Namespace,
					UID:       types.UID(uuid.NewString()),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					EmbeddedSandboxTemplate: tmpl,
				},
			}
			require.NoError(t, fc.Create(t.Context(), sbs))
			defer func() {
				_ = fc.Delete(context.Background(), sbs)
			}()

			expectedSandboxIDs := make([]string, 0, tt.sandboxCount)
			now := metav1.Now()
			for i := 0; i < tt.sandboxCount; i++ {
				sbxName := fmt.Sprintf("%s-%d", templateName, i)
				sbx := &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      sbxName,
						Namespace: Namespace,
						Labels: map[string]string{
							agentsv1alpha1.LabelSandboxTemplate:  templateName,
							agentsv1alpha1.LabelSandboxIsClaimed: "true",
						},
						Annotations: map[string]string{
							agentsv1alpha1.AnnotationClaimTime: tt.claimTime,
							agentsv1alpha1.AnnotationOwner:     user.ID.String(),
						},
						UID:               types.UID(uuid.NewString()),
						CreationTimestamp: now,
					},
					Spec: agentsv1alpha1.SandboxSpec{
						EmbeddedSandboxTemplate: tmpl,
					},
					Status: agentsv1alpha1.SandboxStatus{
						Phase: agentsv1alpha1.SandboxRunning,
						Conditions: []metav1.Condition{
							{
								Type:   string(agentsv1alpha1.SandboxConditionReady),
								Status: metav1.ConditionTrue,
							},
							{
								Type:   string(agentsv1alpha1.SandboxConditionPaused),
								Status: metav1.ConditionFalse,
							},
							{
								Type:   string(agentsv1alpha1.SandboxConditionResumed),
								Status: metav1.ConditionTrue,
							},
						},
						PodInfo: agentsv1alpha1.PodInfo{
							PodIP: "1.2.3.4",
						},
					},
				}
				expectedSandboxID := fmt.Sprintf("%s--%s", Namespace, sbxName)
				if tt.useShortIDs {
					expectedSandboxID = fmt.Sprintf("opaque-short-%d", i)
					sbx.Labels[agentsv1alpha1.LabelSandboxID] = expectedSandboxID
				}
				CreateSandboxWithStatus(t, fc, sbx)
				expectedSandboxIDs = append(expectedSandboxIDs, expectedSandboxID)
			}

			initialPage, apiError := controller.ListSandboxes(NewRequest(t, nil, nil, nil, user))
			require.Nil(t, apiError)
			require.GreaterOrEqual(t, len(initialPage.Body), len(expectedSandboxIDs))

			defer func() {
				for i := 0; i < tt.sandboxCount; i++ {
					sbxName := fmt.Sprintf("%s-%d", templateName, i)
					sbx := &agentsv1alpha1.Sandbox{}
					sbx.Name = sbxName
					sbx.Namespace = Namespace
					_ = fc.Delete(context.Background(), sbx)
				}
			}()

			var nextToken string
			var gotSandboxIDs []string
			for page := 0; page < 10; page++ {
				query := map[string]string{"limit": fmt.Sprintf("%d", tt.limit)}
				if nextToken != "" {
					query["nextToken"] = nextToken
				}

				resp, apiError := controller.ListSandboxes(NewRequest(t, query, nil, nil, user))
				require.Nil(t, apiError, "page %d should not return error", page)
				require.NotEmpty(t, resp.Body, "page %d should return at least one sandbox", page)

				for _, sbx := range resp.Body {
					gotSandboxIDs = append(gotSandboxIDs, sbx.SandboxID)
					assert.Equal(t, tt.claimTime, sbx.StartedAt, "sandbox should keep duplicate claim time")
				}

				nextToken = resp.Headers["x-next-token"]
				if nextToken == "" {
					break
				}
			}

			assert.Empty(t, nextToken, "pagination should finish")
			assert.Len(t, gotSandboxIDs, len(expectedSandboxIDs))
			assert.ElementsMatch(t, expectedSandboxIDs, gotSandboxIDs)
		})
	}
}

func TestListSnapshots(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	adminUser := adminTestUser()

	otherUserID := uuid.New()
	otherUser := &models.CreatedTeamAPIKey{
		ID:   otherUserID,
		Key:  "other-key-123",
		Name: "other",
	}

	createCheckpointInNamespace := func(namespace, name, owner, sandboxID, checkpointID, creationTime string) *agentsv1alpha1.Checkpoint {
		parsedTime, _ := time.Parse(time.RFC3339, creationTime)
		cp := &agentsv1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         namespace,
				UID:               types.UID(uuid.NewString()),
				CreationTimestamp: metav1.NewTime(parsedTime),
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner:     owner,
					agentsv1alpha1.AnnotationSandboxID: sandboxID,
				},
			},
			Spec: agentsv1alpha1.CheckpointSpec{},
			Status: agentsv1alpha1.CheckpointStatus{
				Phase:        agentsv1alpha1.CheckpointSucceeded,
				CheckpointId: checkpointID,
			},
		}
		err := fc.Create(t.Context(), cp)
		assert.NoError(t, err)
		err = fc.Status().Update(t.Context(), cp)
		assert.NoError(t, err)
		return cp
	}

	// Helper to create a checkpoint with given parameters
	createCheckpoint := func(name, owner, sandboxID, checkpointID, creationTime string) *agentsv1alpha1.Checkpoint {
		return createCheckpointInNamespace(Namespace, name, owner, sandboxID, checkpointID, creationTime)
	}

	// deleteCheckpoints returns the per-case cleanup for checkpoints created in Namespace.
	deleteCheckpoints := func(names ...string) func() {
		return func() {
			for _, name := range names {
				cp := &agentsv1alpha1.Checkpoint{}
				cp.Name = name
				cp.Namespace = Namespace
				_ = fc.Delete(context.Background(), cp)
			}
		}
	}

	// pageExpectation defines the expected result for each page in pagination
	type pageExpectation struct {
		count        int  // expected count, -1 means use minCount
		minCount     int  // minimum count when count is -1
		hasNextToken bool // whether x-next-token should be present
	}

	tests := []struct {
		name          string
		setup         func() func() // returns cleanup function
		user          *models.CreatedTeamAPIKey
		query         map[string]string
		pages         []pageExpectation
		expectedIDs   []string      // expected checkpoint IDs in order (for single page tests)
		expectedTotal int           // expected total count across all pages (for multi-page tests)
		expectError   *web.ApiError // expected error response
	}{
		{
			name: "first page with limit",
			setup: func() func() {
				for i := 0; i < 5; i++ {
					createCheckpoint(
						fmt.Sprintf("cp-pagination-%d", i),
						adminUser.ID.String(),
						fmt.Sprintf("sandbox-%d", i),
						fmt.Sprintf("checkpoint-id-%d", i),
						fmt.Sprintf("2024-01-01T00:00:0%dZ", i+1),
					)
				}
				return func() {
					for i := 0; i < 5; i++ {
						cp := &agentsv1alpha1.Checkpoint{}
						cp.Name = fmt.Sprintf("cp-pagination-%d", i)
						cp.Namespace = Namespace
						_ = fc.Delete(context.Background(), cp)
					}
				}
			},
			user:  adminUser,
			query: map[string]string{"limit": "2"},
			pages: []pageExpectation{
				{count: 2, hasNextToken: true},
			},
			expectedIDs: []string{"checkpoint-id-0", "checkpoint-id-1"},
		},
		{
			name: "pagination chain - multiple pages",
			setup: func() func() {
				for i := 0; i < 5; i++ {
					createCheckpoint(
						fmt.Sprintf("cp-chain-%d", i),
						adminUser.ID.String(),
						fmt.Sprintf("sandbox-chain-%d", i),
						fmt.Sprintf("chain-checkpoint-id-%d", i),
						fmt.Sprintf("2024-02-01T00:00:0%dZ", i+1),
					)
				}
				return func() {
					for i := 0; i < 5; i++ {
						cp := &agentsv1alpha1.Checkpoint{}
						cp.Name = fmt.Sprintf("cp-chain-%d", i)
						cp.Namespace = Namespace
						_ = fc.Delete(context.Background(), cp)
					}
				}
			},
			user:  adminUser,
			query: map[string]string{"limit": "2"},
			pages: []pageExpectation{
				{count: 2, hasNextToken: true},
				{count: 2, hasNextToken: true},
				{count: 1, hasNextToken: false},
			},
			expectedTotal: 5,
		},
		{
			name: "pagination chain with duplicate creation timestamps",
			setup: func() func() {
				for i := 0; i < 5; i++ {
					createCheckpoint(
						fmt.Sprintf("cp-duplicate-time-%d", i),
						adminUser.ID.String(),
						fmt.Sprintf("sandbox-duplicate-time-%d", i),
						fmt.Sprintf("duplicate-time-checkpoint-id-%d", i),
						"2024-02-02T00:00:01Z",
					)
				}
				return func() {
					for i := 0; i < 5; i++ {
						cp := &agentsv1alpha1.Checkpoint{}
						cp.Name = fmt.Sprintf("cp-duplicate-time-%d", i)
						cp.Namespace = Namespace
						_ = fc.Delete(context.Background(), cp)
					}
				}
			},
			user:  adminUser,
			query: map[string]string{"limit": "2"},
			pages: []pageExpectation{
				{count: 2, hasNextToken: true},
				{count: 2, hasNextToken: true},
				{count: 1, hasNextToken: false},
			},
			expectedTotal: 5,
		},
		{
			name: "pagination chain with duplicate creation timestamps and checkpoint ids",
			setup: func() func() {
				namespaces := []string{"team-a", "team-b", "team-c", "team-d", "team-e"}
				for i, namespace := range namespaces {
					createCheckpointInNamespace(
						namespace,
						fmt.Sprintf("cp-duplicate-id-%d", i),
						adminUser.ID.String(),
						fmt.Sprintf("sandbox-duplicate-id-%d", i),
						"shared-checkpoint-id",
						"2024-02-03T00:00:01Z",
					)
				}
				return func() {
					for i, namespace := range namespaces {
						cp := &agentsv1alpha1.Checkpoint{}
						cp.Name = fmt.Sprintf("cp-duplicate-id-%d", i)
						cp.Namespace = namespace
						_ = fc.Delete(context.Background(), cp)
					}
				}
			},
			user:  adminUser,
			query: map[string]string{"limit": "2"},
			pages: []pageExpectation{
				{count: 2, hasNextToken: true},
				{count: 2, hasNextToken: true},
				{count: 1, hasNextToken: false},
			},
			expectedTotal: 5,
		},
		{
			name: "no limit returns all",
			setup: func() func() {
				for i := 0; i < 3; i++ {
					createCheckpoint(
						fmt.Sprintf("cp-all-%d", i),
						adminUser.ID.String(),
						fmt.Sprintf("sandbox-all-%d", i),
						fmt.Sprintf("all-checkpoint-id-%d", i),
						fmt.Sprintf("2024-03-01T00:00:0%dZ", i+1),
					)
				}
				return func() {
					for i := 0; i < 3; i++ {
						cp := &agentsv1alpha1.Checkpoint{}
						cp.Name = fmt.Sprintf("cp-all-%d", i)
						cp.Namespace = Namespace
						_ = fc.Delete(context.Background(), cp)
					}
				}
			},
			user:  adminUser,
			query: nil,
			pages: []pageExpectation{
				{count: -1, minCount: 3, hasNextToken: false},
			},
		},
		{
			name: "filter by sandboxID",
			setup: func() func() {
				// Create checkpoints with different sandbox IDs
				createCheckpoint("cp-filter-1", adminUser.ID.String(), "target-sandbox", "filter-cp-1", "2024-04-01T00:00:01Z")
				createCheckpoint("cp-filter-2", adminUser.ID.String(), "other-sandbox", "filter-cp-2", "2024-04-01T00:00:02Z")
				createCheckpoint("cp-filter-3", adminUser.ID.String(), "target-sandbox", "filter-cp-3", "2024-04-01T00:00:03Z")
				return deleteCheckpoints("cp-filter-1", "cp-filter-2", "cp-filter-3")
			},
			user:  adminUser,
			query: map[string]string{"sandboxID": "target-sandbox"},
			pages: []pageExpectation{
				{count: 2, hasNextToken: false},
			},
			expectedIDs: []string{"filter-cp-1", "filter-cp-3"},
		},
		{
			name: "opaque historical sandbox ID filter paginates duplicate timestamps",
			setup: func() func() {
				createCheckpoint("cp-opaque-1", adminUser.ID.String(), "opaque-historical-id", "opaque-cp-1", "2024-04-02T00:00:01Z")
				createCheckpoint("cp-opaque-2", adminUser.ID.String(), "opaque-historical-id", "opaque-cp-2", "2024-04-02T00:00:01Z")
				createCheckpoint("cp-opaque-other", adminUser.ID.String(), "different-historical-id", "opaque-cp-other", "2024-04-02T00:00:01Z")
				return deleteCheckpoints("cp-opaque-1", "cp-opaque-2", "cp-opaque-other")
			},
			user:  adminUser,
			query: map[string]string{"sandboxID": "opaque-historical-id", "limit": "1"},
			pages: []pageExpectation{
				{count: 1, hasNextToken: true},
				{count: 1, hasNextToken: false},
			},
			expectedTotal: 2,
		},
		{
			name: "historical Checkpoint annotation survives later short ID and ignores Checkpoint label",
			setup: func() func() {
				legacyID := Namespace + "--history-sandbox"
				oldCheckpoint := createCheckpoint(
					"cp-history-legacy",
					adminUser.ID.String(),
					legacyID,
					"history-cp-legacy",
					"2024-04-03T00:00:01Z",
				)
				oldCheckpoint.Labels = map[string]string{
					agentsv1alpha1.LabelSandboxID: "opaque-current-id",
				}
				require.NoError(t, fc.Update(t.Context(), oldCheckpoint))
				createCheckpoint(
					"cp-history-short",
					adminUser.ID.String(),
					"opaque-current-id",
					"history-cp-short",
					"2024-04-03T00:00:02Z",
				)
				return deleteCheckpoints("cp-history-legacy", "cp-history-short")
			},
			user:  adminUser,
			query: map[string]string{"sandboxID": Namespace + "--history-sandbox"},
			pages: []pageExpectation{
				{count: 1, hasNextToken: false},
			},
			expectedIDs: []string{"history-cp-legacy"},
		},
		{
			name: "no sandboxID filter returns all",
			setup: func() func() {
				createCheckpoint("cp-nofilter-1", adminUser.ID.String(), "sandbox-a", "nofilter-cp-1", "2024-05-01T00:00:01Z")
				createCheckpoint("cp-nofilter-2", adminUser.ID.String(), "sandbox-b", "nofilter-cp-2", "2024-05-01T00:00:02Z")
				return deleteCheckpoints("cp-nofilter-1", "cp-nofilter-2")
			},
			user:  adminUser,
			query: nil,
			pages: []pageExpectation{
				{count: -1, minCount: 2, hasNextToken: false},
			},
		},
		{
			name: "user isolation - only see own snapshots",
			setup: func() func() {
				// Create checkpoints for admin user
				createCheckpoint("cp-admin-1", adminUser.ID.String(), "admin-sandbox", "admin-cp-1", "2024-06-01T00:00:01Z")
				createCheckpoint("cp-admin-2", adminUser.ID.String(), "admin-sandbox", "admin-cp-2", "2024-06-01T00:00:02Z")
				// Create checkpoints for other user
				createCheckpoint("cp-other-1", otherUser.ID.String(), "other-sandbox", "other-cp-1", "2024-06-01T00:00:03Z")
				return func() {
					for _, name := range []string{"cp-admin-1", "cp-admin-2", "cp-other-1"} {
						cp := &agentsv1alpha1.Checkpoint{}
						cp.Name = name
						cp.Namespace = Namespace
						_ = fc.Delete(context.Background(), cp)
					}
				}
			},
			user:  otherUser,
			query: nil,
			pages: []pageExpectation{
				{count: 1, hasNextToken: false},
			},
			expectedIDs: []string{"other-cp-1"},
		},
		{
			name: "user is nil returns error",
			setup: func() func() {
				return func() {}
			},
			user:  nil,
			query: nil,
			pages: []pageExpectation{
				{count: -1, minCount: 2, hasNextToken: false},
			},
			expectError: &web.ApiError{
				Message: "User not found",
			},
		},
		{
			name: "invalid limit returns 400 error",
			setup: func() func() {
				return func() {}
			},
			user:  adminUser,
			query: map[string]string{"limit": "abc"},
			pages: []pageExpectation{
				{count: -1, minCount: 2, hasNextToken: false},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Invalid limit: abc, must be between %d and %d", models.MinListLimit, models.MaxListLimit),
			},
		},
		{
			name:  "limit exceeds max limit returns 400 error",
			setup: func() func() { return func() {} },
			user:  adminUser,
			query: map[string]string{"limit": "101"},
			pages: []pageExpectation{
				{count: -1, minCount: 0, hasNextToken: false},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Invalid limit: 101, must be between %d and %d", models.MinListLimit, models.MaxListLimit),
			},
		},
		{
			name:  "limit is zero returns 400 error",
			setup: func() func() { return func() {} },
			user:  adminUser,
			query: map[string]string{"limit": "0"},
			pages: []pageExpectation{
				{count: -1, minCount: 0, hasNextToken: false},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Invalid limit: 0, must be between %d and %d", models.MinListLimit, models.MaxListLimit),
			},
		},
		{
			name:  "limit is negative returns 400 error",
			setup: func() func() { return func() {} },
			user:  adminUser,
			query: map[string]string{"limit": "-1"},
			pages: []pageExpectation{
				{count: -1, minCount: 0, hasNextToken: false},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Invalid limit: -1, must be between %d and %d", models.MinListLimit, models.MaxListLimit),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanup := tt.setup()
			defer cleanup()

			var nextToken string
			var allSnapshotIDs []string

			for pageIdx, page := range tt.pages {
				// Build query, adding nextToken if available from previous page
				query := make(map[string]string)
				for k, v := range tt.query {
					query[k] = v
				}
				if nextToken != "" {
					query["nextToken"] = nextToken
				}

				resp, apiError := controller.ListSnapshots(NewRequest(t, query, nil, nil, tt.user))

				// Handle error cases
				if tt.expectError != nil {
					assert.NotNil(t, apiError, "expected error but got nil")
					if apiError != nil {
						assert.Equal(t, tt.expectError.Code, apiError.Code, "error code should match")
						assert.Equal(t, tt.expectError.Message, apiError.Message, "error message should match")
					}
					return
				}
				assert.Nil(t, apiError, "page %d should not return error", pageIdx)

				// Verify count
				if page.count >= 0 {
					assert.Len(t, resp.Body, page.count, "page %d should have %d snapshots", pageIdx, page.count)
				} else {
					assert.GreaterOrEqual(t, len(resp.Body), page.minCount, "page %d should have at least %d snapshots", pageIdx, page.minCount)
				}

				// Verify x-next-token presence
				if page.hasNextToken {
					assert.NotEmpty(t, resp.Headers["x-next-token"], "page %d should have x-next-token", pageIdx)
					nextToken = resp.Headers["x-next-token"]
				} else {
					assert.Empty(t, resp.Headers, "page %d should not have x-next-token", pageIdx)
					nextToken = ""
				}

				// Collect all snapshot IDs for multipage tests
				for _, snapshot := range resp.Body {
					allSnapshotIDs = append(allSnapshotIDs, snapshot.SnapshotID)
					assert.NotNil(t, snapshot.Names, "Names should not be nil")
					assert.Equal(t, []string{}, snapshot.Names)
				}

				// For single page tests, verify expected IDs
				if len(tt.pages) == 1 && len(tt.expectedIDs) > 0 {
					var gotIDs []string
					for _, snapshot := range resp.Body {
						gotIDs = append(gotIDs, snapshot.SnapshotID)
					}
					assert.ElementsMatch(t, tt.expectedIDs, gotIDs, "snapshot IDs should match expected")
				}
			}

			// For multipage tests, verify total count
			if tt.expectedTotal > 0 {
				assert.Len(t, allSnapshotIDs, tt.expectedTotal, "total snapshots across all pages should be %d", tt.expectedTotal)
			}
		})
	}
}

func TestListSnapshotsResponseJSON(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	adminUser := adminTestUser()
	parsedTime, _ := time.Parse(time.RFC3339, "2024-02-01T00:00:00Z")
	cp := &agentsv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "cp-json-test",
			Namespace:         Namespace,
			UID:               types.UID(uuid.NewString()),
			CreationTimestamp: metav1.NewTime(parsedTime),
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner:     adminUser.ID.String(),
				agentsv1alpha1.AnnotationSandboxID: "sandbox-json-test",
			},
		},
		Spec: agentsv1alpha1.CheckpointSpec{},
		Status: agentsv1alpha1.CheckpointStatus{
			Phase:        agentsv1alpha1.CheckpointSucceeded,
			CheckpointId: "cp-json-id",
		},
	}
	require.NoError(t, fc.Create(t.Context(), cp))
	require.NoError(t, fc.Status().Update(t.Context(), cp))

	req := httptest.NewRequest(http.MethodGet, "/snapshots", nil)
	req.Header.Set(models.HeaderApiKey, InitKey)
	rec := httptest.NewRecorder()
	controller.mux.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"names":[]`)
	assert.NotContains(t, rec.Body.String(), `"names":null`)
}
