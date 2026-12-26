package jenkins

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coolguy1771/signalbox/api/worker"

	"github.com/coolguy1771/signalbox-sdk/adapter"
	"github.com/coolguy1771/signalbox-sdk/adapter/adaptertest"
	"github.com/coolguy1771/signalbox-sdk/credential"
)

const declared = `{"property":[{},{"parameterDefinitions":[{"name":"SIGNALBOX_CORRELATION_ID"},{"name":"SIGNALBOX_REF"},{"name":"count"}]}]}`

func newCall(t *testing.T, routes map[string]http.HandlerFunc) adapter.Call {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, token, _ := r.BasicAuth()
		assert.Equal(t, "robot:s3cret", user+":"+token)
		h, ok := routes[r.Method+" "+r.URL.EscapedPath()]
		if !ok {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.EscapedPath())
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL + "/ci")
	require.NoError(t, err)
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return adapter.Call{InstanceID: "east", BaseURL: base, HTTP: client, Credential: credential.NewSecret("robot", "s3cret")}
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func task() worker.CreateRunTask {
	ref := "refs/heads/main"
	return worker.CreateRunTask{
		CorrelationId: "corr_1", NativePipelineId: "payments/billing", Ref: &ref, Revision: strings.Repeat("a", 40),
		RevisionPolicy: worker.CreateRunTaskRevisionPolicyVERIFY, Inputs: map[string]any{"count": 3.0},
	}
}

const (
	jobAPI   = "GET /ci/job/payments/job/billing/api/json"
	jobBuild = "POST /ci/job/payments/job/billing/buildWithParameters"
	queueAPI = "GET /ci/queue/api/json"
	itemAPI  = "GET /ci/queue/item/77/api/json"
)

func requireCode(t *testing.T, err error, code adapter.Code) {
	t.Helper()
	var refused *adapter.Refused
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, code, refused.Code)
}

func TestManifest(t *testing.T) {
	t.Parallel()
	adaptertest.CheckManifest(t, Adapter{})
}

func TestCreateQueuesABuild(t *testing.T) {
	t.Parallel()
	call := newCall(t, map[string]http.HandlerFunc{
		jobAPI: reply(200, declared),
		jobBuild: func(w http.ResponseWriter, r *http.Request) {
			assert.Empty(t, r.URL.RawQuery, "parameters must not reach access logs")
			assert.NoError(t, r.ParseForm())
			assert.Equal(t, url.Values{"SIGNALBOX_CORRELATION_ID": {"corr_1"}, "SIGNALBOX_REF": {"refs/heads/main"}, "count": {"3"}}, r.PostForm)
			w.Header().Set("Location", "https://ci.example/ci/queue/item/77/")
			w.WriteHeader(http.StatusCreated)
		},
	})
	n, err := Adapter{}.CreatePipelineRun(t.Context(), call, task())
	require.NoError(t, err)
	assert.Equal(t, "payments/billing/queue:77", n.ID)
}

// Jenkins would drop these parameters without an error, so no build may start.
func TestCreateRefusesWhatJenkinsWouldDrop(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		job    string
		change func(*worker.CreateRunTask)
	}{
		"no correlation parameter": {`{"property":[]}`, func(k *worker.CreateRunTask) { k.Inputs = nil }},
		"undeclared input":         {declared, func(k *worker.CreateRunTask) { k.Inputs = map[string]any{"other": "x"} }},
		"reserved input":           {declared, func(k *worker.CreateRunTask) { k.Inputs = map[string]any{"signalbox_ref": "x"} }},
		"nested input":             {declared, func(k *worker.CreateRunTask) { k.Inputs = map[string]any{"count": []any{1}} }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := task()
			tc.change(&k)
			_, err := Adapter{}.CreatePipelineRun(t.Context(), newCall(t, map[string]http.HandlerFunc{jobAPI: reply(200, tc.job)}), k)
			requireCode(t, err, worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT)
		})
	}
}

func TestCreateRefusesUnsafeTargets(t *testing.T) {
	t.Parallel()
	call := newCall(t, nil)
	for _, id := range []string{"", "a//b", "../script", "a/..", "a?x=1", "a#b"} {
		k := task()
		k.NativePipelineId = id
		_, err := Adapter{}.CreatePipelineRun(t.Context(), call, k)
		requireCode(t, err, worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT)
	}
	k := task()
	k.RevisionPolicy = worker.CreateRunTaskRevisionPolicyEXACT
	_, err := Adapter{}.CreatePipelineRun(t.Context(), call, k)
	requireCode(t, err, worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT)
}

func TestCreateSeparatesRefusedFromUnclear(t *testing.T) {
	t.Parallel()
	create := func(job, build http.HandlerFunc) error {
		_, err := Adapter{}.CreatePipelineRun(t.Context(), newCall(t, map[string]http.HandlerFunc{jobAPI: job, jobBuild: build}), task())
		return err
	}
	requireCode(t, create(reply(502, ""), nil), worker.TaskResultCreateErrorCodePROVIDERUNAVAILABLE)
	requireCode(t, create(reply(200, declared), reply(403, "")), worker.TaskResultCreateErrorCodePROVIDERDENIED)

	var refused *adapter.Refused
	for name, h := range map[string]http.HandlerFunc{"server error": reply(502, ""), "accepted without a queue item": reply(201, "")} {
		err := create(reply(200, declared), h)
		require.Error(t, err, name)
		assert.NotErrorAs(t, err, &refused, name)
	}
}

func TestBranchJobsKeepTheirEscapedName(t *testing.T) {
	t.Parallel()
	k := task()
	k.NativePipelineId = "app/feature%2Fx"
	call := newCall(t, map[string]http.HandlerFunc{"GET /ci/job/app/job/feature%252Fx/api/json": reply(404, "")})
	_, err := Adapter{}.CreatePipelineRun(t.Context(), call, k)
	requireCode(t, err, worker.TaskResultCreateErrorCodePROVIDERNOTFOUND)
}

func TestFind(t *testing.T) {
	t.Parallel()
	const param = `{"parameters":[{"name":"SIGNALBOX_CORRELATION_ID","value":"corr_1"}]}`
	sha := strings.Repeat("a", 40)
	find := func(queue, builds string) (adapter.Native, error) {
		return Adapter{}.FindPipelineRun(t.Context(), newCall(t, map[string]http.HandlerFunc{queueAPI: reply(200, queue), jobAPI: reply(200, builds)}), task())
	}

	n, err := find(`{"items":[{"id":77,"actions":[{},`+param+`]}]}`, `{}`)
	require.NoError(t, err)
	assert.Equal(t, "payments/billing/queue:77", n.ID)

	n, err = find(`{"items":[]}`, `{"builds":[{"number":483,"actions":[]},{"number":482,"actions":[`+param+`,{"lastBuiltRevision":{"SHA1":"`+sha+`"}}]}]}`)
	require.NoError(t, err)
	assert.Equal(t, "payments/billing/482", n.ID)
	assert.Equal(t, sha, n.Revision)
	assert.True(t, strings.HasSuffix(n.URL, "/ci/job/payments/job/billing/482/"), n.URL)

	n, err = find(`{}`, `{"builds":[{"number":1,"actions":[`+param+`,{"lastBuiltRevision":{"SHA1":"x"}},{"lastBuiltRevision":{"SHA1":"y"}}]}]}`)
	require.NoError(t, err)
	assert.Empty(t, n.Revision, "two checkouts do not say which one is the pipeline's")

	_, err = find(`{}`, `{"builds":[{"number":1,"actions":[]}]}`)
	require.ErrorIs(t, err, adapter.ErrProvenAbsent)

	full := strings.TrimSuffix(strings.Repeat(`{"number":1,"actions":[]},`, maxBuilds), ",")
	_, err = find(`{}`, fmt.Sprintf(`{"builds":[%s]}`, full))
	require.Error(t, err)
	assert.NotErrorIs(t, err, adapter.ErrProvenAbsent, "a full page proves nothing")
}

func TestCancel(t *testing.T) {
	t.Parallel()
	cancel := func(id string, routes map[string]http.HandlerFunc) error {
		return Adapter{}.CancelPipelineRun(t.Context(), newCall(t, routes), worker.CancelRunTask{NativeRunId: id})
	}
	const stopBuild, cancelItem = "POST /ci/job/payments/job/billing/482/stop", "POST /ci/queue/cancelItem"

	require.NoError(t, cancel("payments/billing/482", map[string]http.HandlerFunc{stopBuild: reply(302, "")}))
	require.NoError(t, cancel("payments/billing/queue:77", map[string]http.HandlerFunc{itemAPI: reply(200, `{}`), cancelItem: reply(204, "")}))
	require.NoError(t, cancel("payments/billing/queue:77", map[string]http.HandlerFunc{itemAPI: reply(200, `{"cancelled":true}`)}))

	reads := 0
	require.NoError(t, cancel("payments/billing/queue:77", map[string]http.HandlerFunc{
		itemAPI: func(w http.ResponseWriter, r *http.Request) {
			reads++
			if reads == 1 {
				reply(200, `{}`)(w, r)
				return
			}
			reply(200, `{"executable":{"number":482}}`)(w, r)
		},
		cancelItem: reply(404, ""), stopBuild: reply(302, ""),
	}), "an item that starts while it is being cancelled")

	for _, id := range []string{"", "482", "payments/billing/x", "payments/billing/queue:", "payments/../482"} {
		requireCode(t, cancel(id, nil), worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT)
	}
}

func TestConclusionIsAlwaysCanonical(t *testing.T) {
	t.Parallel()
	for _, result := range []string{"SUCCESS", "UNSTABLE", "FAILURE", "NOT_BUILT", "ABORTED", "", "NEW_IN_A_PLUGIN"} {
		assert.True(t, Conclusion(result).Valid(), result)
	}
}
