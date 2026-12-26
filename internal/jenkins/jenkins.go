// Package jenkins starts, finds and stops Jenkins builds.
//
// A native pipeline ID is the job's full name, such as "payments/billing". A run
// is "payments/billing/482" once it has a build number, and
// "payments/billing/queue:77" while it waits. Jenkins does not allow a colon in a
// job name, so the two forms cannot be confused.
package jenkins

import (
	"context"
	_ "embed" // For the manifest.
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/coolguy1771/signalbox/api/worker"

	"github.com/coolguy1771/signalbox-sdk/adapter"
)

// Parameters that this adapter sets. A job must declare the first one. The others
// are sent only to a job that declares them.
const (
	paramCorrelation = "SIGNALBOX_CORRELATION_ID"
	paramRef         = "SIGNALBOX_REF"
	paramRevision    = "SIGNALBOX_REVISION"
	reservedPrefix   = "SIGNALBOX_"
)

// maxBuilds is how many recent builds a lookup reads. Jenkins loads each one from
// disk, so the number is kept small.
const maxBuilds = 100

//go:embed manifest.json
var manifestJSON []byte

var manifest = func() (m adapter.Manifest) {
	if err := json.Unmarshal(manifestJSON, &m); err != nil {
		panic(err) // The file is compiled in, and a test reads it.
	}
	return m
}()

// Adapter implements the CI contract for Jenkins.
type Adapter struct{}

var (
	_ adapter.PipelineRunCreator   = Adapter{}
	_ adapter.PipelineRunFinder    = Adapter{}
	_ adapter.PipelineRunCanceller = Adapter{}
)

// Manifest implements adapter.Adapter.
func (Adapter) Manifest() adapter.Manifest { return manifest }

var queueItem = regexp.MustCompile(`/queue/item/([0-9]+)/?$`)

// CreatePipelineRun queues a build.
func (Adapter) CreatePipelineRun(ctx context.Context, call adapter.Call, task worker.CreateRunTask) (adapter.Native, error) {
	if task.RevisionPolicy == worker.CreateRunTaskRevisionPolicyEXACT {
		return adapter.Native{}, invalid("Jenkins cannot promise to build an exact commit")
	}
	job, err := jobPath(task.NativePipelineId)
	if err != nil {
		return adapter.Native{}, err
	}
	declared, err := parameters(ctx, call, job)
	if err != nil {
		return adapter.Native{}, adapter.NotSent(err)
	}
	form, err := buildForm(task, declared)
	if err != nil {
		return adapter.Native{}, err
	}
	// The parameters go in the body, because query strings end up in access logs.
	res, err := post(ctx, call, endpoint(call, job, "buildWithParameters"), form)
	if err != nil {
		return adapter.Native{}, err
	}
	if err := adapter.CheckResponse(res); err != nil {
		return adapter.Native{}, err
	}
	m := queueItem.FindStringSubmatch(res.Header.Get("Location"))
	if m == nil {
		// Jenkins accepted the build, so this must not look like a refusal.
		return adapter.Native{}, errors.New("jenkins returned no queue item")
	}
	return adapter.Native{ID: task.NativePipelineId + "/queue:" + m[1]}, nil
}

// buildForm refuses inputs that the job does not declare. Jenkins would drop them
// without an error: the build would run with a default value, and without the
// correlation ID a later lookup would wrongly prove that it never started.
func buildForm(task worker.CreateRunTask, declared []string) (url.Values, error) {
	if !slices.Contains(declared, paramCorrelation) {
		return nil, invalid("the job does not declare the parameter " + paramCorrelation)
	}
	form := url.Values{paramCorrelation: {task.CorrelationId}}
	if task.Ref != nil && slices.Contains(declared, paramRef) {
		form.Set(paramRef, *task.Ref)
	}
	if slices.Contains(declared, paramRevision) {
		form.Set(paramRevision, task.Revision)
	}
	for name, value := range task.Inputs {
		if strings.HasPrefix(strings.ToUpper(name), reservedPrefix) {
			return nil, invalid("an input uses a reserved name")
		}
		if !slices.Contains(declared, name) {
			return nil, invalid("an input is not a parameter of the job")
		}
		switch v := value.(type) {
		case string:
			form.Set(name, v)
		case bool:
			form.Set(name, strconv.FormatBool(v))
		case float64:
			form.Set(name, strconv.FormatFloat(v, 'f', -1, 64))
		default:
			return nil, invalid("an input is not a string, number or boolean")
		}
	}
	return form, nil
}

func parameters(ctx context.Context, call adapter.Call, job []string) ([]string, error) {
	var doc struct {
		Property []struct {
			ParameterDefinitions []struct{ Name string }
		}
	}
	if err := get(ctx, call, job, "property[parameterDefinitions[name]]", &doc); err != nil {
		return nil, err
	}
	var names []string
	for _, p := range doc.Property {
		for _, d := range p.ParameterDefinitions {
			names = append(names, d.Name)
		}
	}
	return names, nil
}

type action struct {
	Parameters []struct {
		Name  string
		Value any
	}
	LastBuiltRevision *struct{ SHA1 string }
}

func correlated(actions []action, id string) bool {
	for _, a := range actions {
		for _, p := range a.Parameters {
			if p.Name == paramCorrelation && p.Value == id {
				return true
			}
		}
	}
	return false
}

// revision returns the commit that a build checked out. A build that checked out
// several, such as one with a shared library, does not say which is its own.
func revision(actions []action) string {
	found := ""
	for _, a := range actions {
		if a.LastBuiltRevision == nil {
			continue
		}
		if found != "" && found != a.LastBuiltRevision.SHA1 {
			return ""
		}
		found = a.LastBuiltRevision.SHA1
	}
	return found
}

// FindPipelineRun searches the queue and then the recent builds. The order
// matters: an item leaves the queue when it becomes a build, so the other order
// could miss it in both places.
func (Adapter) FindPipelineRun(ctx context.Context, call adapter.Call, task worker.CreateRunTask) (adapter.Native, error) {
	job, err := jobPath(task.NativePipelineId)
	if err != nil {
		return adapter.Native{}, err
	}
	var queue struct {
		Items []struct {
			ID      int64
			Actions []action
		}
	}
	if err := get(ctx, call, []string{"queue"}, "items[id,actions[parameters[name,value]]]", &queue); err != nil {
		return adapter.Native{}, err
	}
	for _, item := range queue.Items {
		if correlated(item.Actions, task.CorrelationId) {
			return adapter.Native{ID: fmt.Sprintf("%s/queue:%d", task.NativePipelineId, item.ID)}, nil
		}
	}

	var doc struct {
		Builds []struct {
			Number  int64
			Actions []action
		}
	}
	tree := fmt.Sprintf("builds[number,actions[parameters[name,value],lastBuiltRevision[SHA1]]]{0,%d}", maxBuilds)
	if err := get(ctx, call, job, tree, &doc); err != nil {
		return adapter.Native{}, err
	}
	for _, b := range doc.Builds {
		if correlated(b.Actions, task.CorrelationId) {
			number := strconv.FormatInt(b.Number, 10)
			return adapter.Native{
				ID:       task.NativePipelineId + "/" + number,
				URL:      endpoint(call, job, number).String() + "/",
				Revision: revision(b.Actions),
			}, nil
		}
	}
	if len(doc.Builds) >= maxBuilds {
		return adapter.Native{}, errors.New("the build could be older than the builds that were searched")
	}
	return adapter.Native{}, adapter.ErrProvenAbsent
}

// CancelPipelineRun stops a build, or removes it from the queue.
func (Adapter) CancelPipelineRun(ctx context.Context, call adapter.Call, task worker.CancelRunTask) error {
	name, run, ok := cutLast(task.NativeRunId)
	if !ok {
		return invalid("the run ID is not valid")
	}
	job, err := jobPath(name)
	if err != nil {
		return err
	}
	id, queued := strings.CutPrefix(run, "queue:")
	if _, err := strconv.ParseUint(id, 10, 63); err != nil {
		return invalid("the run ID is not valid")
	}
	if !queued {
		return stop(ctx, call, job, id)
	}

	// The item can become a build between the two requests, so look a second time.
	for range 2 {
		var item struct {
			Cancelled  bool
			Executable *struct{ Number int64 }
		}
		if err := get(ctx, call, []string{"queue", "item", id}, "cancelled,executable[number]", &item); err != nil {
			return err
		}
		if item.Cancelled {
			return nil
		}
		if item.Executable != nil {
			return stop(ctx, call, job, strconv.FormatInt(item.Executable.Number, 10))
		}
		res, err := post(ctx, call, endpoint(call, []string{"queue"}, "cancelItem"), url.Values{"id": {id}})
		if err != nil {
			return err
		}
		if res.StatusCode != http.StatusNotFound {
			return checkAction(res)
		}
	}
	return errors.New("the queue item could not be cancelled")
}

func stop(ctx context.Context, call adapter.Call, job []string, number string) error {
	res, err := post(ctx, call, endpoint(call, job, number, "stop"), nil)
	if err != nil {
		return err
	}
	return checkAction(res)
}

// checkAction accepts a redirect, which is how Jenkins answers a form that worked.
func checkAction(res *adapter.Response) error {
	if res.StatusCode == http.StatusFound || res.StatusCode == http.StatusSeeOther {
		return nil
	}
	return adapter.CheckResponse(res)
}

func cutLast(s string) (before, after string, ok bool) {
	i := strings.LastIndexByte(s, '/')
	if i < 0 {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

// jobPath turns "a/b" into the elements of /job/a/job/b. Every segment is checked,
// so an ID cannot reach another endpoint such as /script.
func jobPath(name string) ([]string, error) {
	var path []string
	for segment := range strings.SplitSeq(name, "/") {
		if segment == "" || segment == "." || segment == ".." || strings.ContainsAny(segment, `?*\!@#$^&|<>[]:;`) {
			return nil, invalid("the job name is not valid")
		}
		// Jenkins stores a branch name such as feature/x as feature%2Fx, so the
		// percent sign itself has to be escaped.
		path = append(path, "job", url.PathEscape(segment))
	}
	return path, nil
}

func invalid(message string) error {
	return &adapter.Refused{Code: worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT, Err: errors.New(message)}
}

func authorize(call adapter.Call) func(*http.Request) {
	return func(r *http.Request) { r.SetBasicAuth(call.Credential.Username, call.Credential.Reveal()) }
}

func endpoint(call adapter.Call, path []string, more ...string) *url.URL {
	return call.BaseURL.JoinPath(slices.Concat(path, more)...) //nolint:gosec // jobPath checks and escapes every variable element.
}

func get(ctx context.Context, call adapter.Call, path []string, tree string, out any) error {
	u := endpoint(call, path, "api", "json")
	u.RawQuery = url.Values{"tree": {tree}}.Encode()
	return call.GetJSON(ctx, u, authorize(call), adapter.CheckResponse, out)
}

// post needs no CSRF crumb, because Jenkins exempts requests that use an API token.
func post(ctx context.Context, call adapter.Call, u *url.URL, form url.Values) (*adapter.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	authorize(call)(req)
	return call.Do(req)
}
