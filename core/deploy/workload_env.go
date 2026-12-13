package deploy

import containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"

// WorkloadEnv, when set, adds variables to every replica's environment just
// before it starts (the OTLP receiver's OTEL_* variables, core/api
// ops_traces.go). It must only add keys the map does not have, so a user's
// own variables always win. join is nil without a network component.
var WorkloadEnv func(projectID, envID, resourceID, deploymentID string, replica int, join *containerv1.NetworkJoin, env map[string]string)
