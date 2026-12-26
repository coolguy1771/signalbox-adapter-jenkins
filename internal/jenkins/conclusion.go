package jenkins

import "github.com/coolguy1771/signalbox/api/worker"

// Conclusion maps the result of a finished Jenkins build to the canonical value
// that every provider shares. Discovery will use it for each build it observes.
//
// Jenkins reports SUCCESS, UNSTABLE, FAILURE, NOT_BUILT or ABORTED. The canonical
// values are SUCCEEDED, FAILED, CANCELLED, SKIPPED, TIMED_OUT and UNKNOWN.
//
// TODO: map the results. UNKNOWN is safe but tells the reader nothing.
func Conclusion(result string) worker.BasicFieldsConclusion {
	_ = result
	return worker.BasicFieldsConclusionUNKNOWN
}
