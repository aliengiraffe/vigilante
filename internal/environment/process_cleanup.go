package environment

import "context"

type processGroupCleanupKey struct{}

// WithProcessGroupCleanup opts a Run call into process-group cancellation on
// Unix and bounded output-pipe draining. Use it for short-lived probes whose
// children must not outlive the command's context, not detached agent sessions.
func WithProcessGroupCleanup(ctx context.Context) context.Context {
	return context.WithValue(ctx, processGroupCleanupKey{}, true)
}
