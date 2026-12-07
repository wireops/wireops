// Package protocol defines the shared WebSocket message types used for
// communication between the wireops server (control plane) and remote workers.
package protocol

import "time"

const DefaultJobTimeout = 10 * time.Minute

const CapabilityProjectIdentityMigrationV1 = "project_identity_migration_v1"

// CapabilityExecOneShotV1 marks a worker that handles MsgExec: a single
// non-interactive `docker exec` returning separated stdout/stderr and the real
// exit code. A server talking to a worker without it has to fall back to
// driving a pty session, which can only return one interleaved stream.
const CapabilityExecOneShotV1 = "exec_one_shot_v1"

// CapabilityResourceInventoryV1 marks a worker whose resource response says
// whether every resource family was collected. Older workers can still return
// useful data, but cannot distinguish an empty project from an incomplete
// inventory.
const CapabilityResourceInventoryV1 = "resource_inventory_v1"

// CapabilityContainerLogsFilterV1 marks a worker that applies time-window and
// regex filtering before sending logs back to the server.
const CapabilityContainerLogsFilterV1 = "container_logs_filter_v1"

// CapabilityImageDigestV1 enables local image inspection during deploy post-checks.
const CapabilityImageDigestV1 = "image_digest_v1"

// FeatureDeployOperationsV1 advertises the REST operation and commit precondition.
const FeatureDeployOperationsV1 = "deploy_operations_v1"

// MessageType identifies the type of a WebSocket message.
type MessageType string

const (
	// Server → Worker commands
	MsgDeploy            MessageType = "deploy"
	MsgRedeploy          MessageType = "redeploy"
	MsgTeardown          MessageType = "teardown"
	MsgProbe             MessageType = "probe"
	MsgInspect           MessageType = "inspect"
	MsgGetStatus         MessageType = "get_status"
	MsgGetResources      MessageType = "get_resources"
	MsgStopContainer     MessageType = "stop_container"
	MsgRestartContainer  MessageType = "restart_container"
	MsgGetContainerStats MessageType = "get_container_stats"
	MsgGetContainerLogs  MessageType = "get_container_logs"
	MsgExec              MessageType = "exec"

	MsgDiscoverProjects MessageType = "discover_projects"
	MsgReadFile         MessageType = "read_file"
	MsgRunJob           MessageType = "run_job"
	MsgKillJob          MessageType = "kill_job"
	MsgCancelCommand    MessageType = "cancel_command"
	MsgGetMetrics       MessageType = "get_metrics"
	MsgGetMetricsResult MessageType = "get_metrics_result"
	MsgAck              MessageType = "ack"

	// Terminal session — server → worker. Open goes through the normal
	// throttled dispatch path; Input/Resize/Close are fire-and-forget and
	// must reach an already-open session immediately, so they bypass
	// throttling on the worker side (see worker/transport).
	MsgTerminalOpen   MessageType = "terminal_open"
	MsgTerminalInput  MessageType = "terminal_input"
	MsgTerminalResize MessageType = "terminal_resize"
	MsgTerminalClose  MessageType = "terminal_close"

	// Server → Worker lifecycle
	MsgRequestRenewal   MessageType = "request_renewal"
	MsgForceRebootstrap MessageType = "force_rebootstrap"

	// Worker → Server responses/events
	MsgResult        MessageType = "result"
	MsgHeartbeat     MessageType = "heartbeat"
	MsgJobCompleted  MessageType = "job_completed"
	MsgCommandOutput MessageType = "command_output"

	// Terminal session — worker → server, unsolicited.
	MsgTerminalOutput MessageType = "terminal_output"
	MsgTerminalClosed MessageType = "terminal_closed"
)

// Envelope wraps every WebSocket message so the receiver can inspect Type
// before deserializing the Payload.
type Envelope struct {
	Type    MessageType `json:"type"`
	Payload interface{} `json:"payload"`
}

// DeployCommand is sent from the server to a worker to run `docker compose up`.
type DeployCommand struct {
	// CommandID is a unique identifier for correlating the response. It stays
	// stable across redelivery attempts of the same logical command and is
	// used by the worker to detect and skip duplicate execution.
	CommandID string `json:"command_id"`

	// MessageID identifies this specific delivery attempt of the envelope
	// (changes on every resend/redispatch) and is used for transport-level ack.
	MessageID string `json:"message_id,omitempty"`

	// StackID, CommitSHA, and Trigger are informational — used for worker-side logging.
	StackID    string `json:"stack_id"`
	CommitSHA  string `json:"commit_sha"`
	Trigger    string `json:"trigger"` // cron, manual, webhook, rollback, etc.
	QueueTotal int    `json:"queue_total,omitempty"`

	// ComposeFileB64 is the base64-encoded rendered compose YAML content.
	// The worker writes this to a temp file before running the command.
	ComposeFileB64 string `json:"compose_file_b64"`

	// EnvFileB64 is the base64-encoded content of a .env file to be written by
	// the worker in its working directory before running docker compose.
	// If empty, the worker should remove any existing .env file in the work dir.
	// This keeps .env handling consistent across deploy commands.
	EnvFileB64 string `json:"env_file_b64,omitempty"`

	// ForcePull, when true, makes the worker run `docker compose pull`
	// (image always re-pulled) before `up`. Sourced from a stack's
	// wireops.yaml compose.force_pull; defaults to false.
	ForcePull bool `json:"force_pull,omitempty"`

	// RemoveOrphans controls whether `--remove-orphans` is passed to
	// `docker compose up`. Defaults to true to preserve pre-existing
	// behavior; only false when a stack's wireops.yaml explicitly opts out.
	RemoveOrphans bool `json:"remove_orphans,omitempty"`

	// RegistryAuthB64 is a base64-encoded docker config.json
	// ({"auths":{"<host>":{"auth":"base64(user:pass)"}}}) built server-side
	// from registered credentials whose normalized registry host exactly
	// matches images in the final rendered Compose file. The worker writes it to a
	// per-command DOCKER_CONFIG dir so `docker compose pull`/`up` can
	// authenticate against a private registry without touching the host's
	// global docker credential store. Empty when every image pulls anonymously.
	RegistryAuthB64 string `json:"registry_auth_b64,omitempty"`

	// InsecureRegistries lists the registry hosts (from RegistryAuthB64)
	// whose credential was marked "insecure" (plain HTTP or a self-signed
	// TLS cert). The worker uses this to preflight-check the host's own
	// Docker daemon already trusts them (via insecure-registries in
	// daemon.json) before attempting a pull, and to relax its own
	// validation handshake for these hosts.
	InsecureRegistries []string `json:"insecure_registries,omitempty"`

	// PullTimeoutSeconds bounds the worker's `docker compose pull` step,
	// independent of UpTimeoutSeconds — a slow registry/large image shouldn't
	// need a bigger deploy_timeout_seconds just to survive the download.
	// Sourced from config.GetPullTimeout(); if zero (older/queued command),
	// the worker falls back to its own conservative default.
	PullTimeoutSeconds int `json:"pull_timeout_seconds,omitempty"`

	// UpTimeoutSeconds bounds the worker's `docker compose up` step, run
	// after images are already pulled. Sourced from the stack's own
	// deploy_timeout_seconds or config.GetDeployTimeout(); if zero, the
	// worker falls back to its own conservative default.
	UpTimeoutSeconds int `json:"up_timeout_seconds,omitempty"`
}

// RedeployCommand extends DeployCommand with force-recreate options.
type RedeployCommand struct {
	DeployCommand
	RecreateContainers bool                  `json:"recreate_containers"`
	RecreateVolumes    bool                  `json:"recreate_volumes"`
	RecreateNetworks   bool                  `json:"recreate_networks"`
	ProjectMigration   *ProjectMigrationSpec `json:"project_migration,omitempty"`
}

// ProjectMigrationSpec asks a capable worker to move only this stack's
// labelled containers from a previously deployed Compose project identity to
// the identity in DeployCommand.ComposeFileB64. The previous revision is kept
// for a best-effort rollback if the new compose up fails.
type ProjectMigrationSpec struct {
	PreviousProjectName string `json:"previous_project_name"`
	TargetProjectName   string `json:"target_project_name"`
	PreviousComposeB64  string `json:"previous_compose_b64"`
}

// TeardownCommand is sent from the server to a worker to run `docker compose down`.
// The worker uses the rendered compose file so docker compose knows which containers to stop.
type TeardownCommand struct {
	// CommandID is a unique identifier for correlating the response. Stable
	// across redelivery attempts of the same logical command.
	CommandID string `json:"command_id"`

	// MessageID identifies this specific delivery attempt of the envelope.
	MessageID string `json:"message_id,omitempty"`

	// StackID is informational, used for worker-side logging.
	StackID string `json:"stack_id"`

	// ComposeFileB64 is the base64-encoded rendered compose YAML so the worker
	// can run `docker compose -f <file> down` with the correct project context.
	ComposeFileB64 string `json:"compose_file_b64"`

	// EnvFileB64 is the base64-encoded content of a .env file to be written by
	// the worker before running docker compose down. If empty, any existing .env
	// file in the work directory is removed.
	EnvFileB64 string `json:"env_file_b64,omitempty"`
}

// CommandResult is sent from the worker back to the server after executing a command.
type CommandResult struct {
	MessageID string `json:"message_id,omitempty"`
	CommandID string `json:"command_id"`
	Output    string `json:"output"`
	// Error is non-empty if the command failed.
	Error string `json:"error,omitempty"`
	// ComposeUpMs is the wall-clock duration of the actual `docker compose
	// up` (or equivalent) execution on the worker, in milliseconds. Optional:
	// zero means the worker didn't report it (e.g. an older worker version,
	// or a command type that doesn't run compose up), in which case the
	// server treats compose_up as "unknown" rather than showing a false 0ms.
	ComposeUpMs int64 `json:"compose_up_ms,omitempty"`
	// TimedOut reports that the worker killed the command because one of the
	// budgets it was handed expired (DeployCommand.PullTimeoutSeconds /
	// UpTimeoutSeconds), rather than because the command itself failed.
	// Error still carries docker's own message, but that message is only
	// `signal: killed` — indistinguishable from an OOM kill — so the reason
	// has to travel as a flag rather than be matched out of the text.
	// TimedOutStep names which budget ran out: "pull" or "up".
	//
	// Optional: an older worker omits both, which the server reads as "not a
	// timeout" and handles exactly as it did before the fields existed.
	TimedOut     bool                    `json:"timed_out,omitempty"`
	TimedOutStep string                  `json:"timed_out_step,omitempty"`
	ImageDigests *ImageDigestObservation `json:"image_digests,omitempty"`
}

// ProbeCommand is sent from the server to a worker to check whether a compose
// project already has running or stopped containers. The worker runs
// `docker compose ps` and responds with a CommandResult whose Output is a
// JSON-encoded ProbeResult.
type ProbeCommand struct {
	// CommandID correlates the response.
	CommandID string `json:"command_id"`

	// StackID is informational (used for logging on the worker side).
	StackID string `json:"stack_id"`

	// ComposeFileB64 is the base64-encoded compose YAML; the worker writes it
	// temporarily so `docker compose ps` can resolve the project name correctly.
	ComposeFileB64 string `json:"compose_file_b64"`

	// EnvFileB64 is the base64-encoded content of a .env file to be written by
	// the worker before running docker compose ps. If empty, any existing .env
	// file in the work directory is removed.
	EnvFileB64 string `json:"env_file_b64,omitempty"`
}

// ProbeResult is the JSON payload inside CommandResult.Output after a ProbeCommand.
type ProbeResult struct {
	// ContainerCount is the total number of containers (any state) found for the project.
	ContainerCount int `json:"container_count"`

	// Services lists the names of services that have containers on this host.
	Services []string `json:"services,omitempty"`
}

// GetStatusCommand asks the worker for live container statuses and labels for a project.
type GetStatusCommand struct {
	CommandID   string `json:"command_id"`
	StackID     string `json:"stack_id,omitempty"`
	ProjectName string `json:"project_name"`
	// A server only sets this for workers that advertise image_digest_v1.
	ImageDigestServices []string `json:"image_digest_services,omitempty"`
}

// InspectCommand queries the worker for the currently running commit SHA
// from the running container's wireops.commit label.
type InspectCommand struct {
	CommandID string `json:"command_id"`
	StackID   string `json:"stack_id"`
}

// InspectResult is the JSON payload inside CommandResult.Output after an InspectCommand.
type InspectResult struct {
	// CommitSHA is the first commit label the worker found, which is what a
	// caller that only needs "roughly which revision is this" reads.
	CommitSHA string `json:"commit_sha"`
	// CommitSHAs lists every distinct non-empty commit label found across the
	// stack's containers, in the order Docker returned them. One entry means
	// every container agrees; more than one means a deploy left the stack
	// straddling two revisions, which is what a `docker compose up` killed
	// mid-sequence does.
	//
	// Omitted by a worker older than this field. A caller must read that as
	// "this worker cannot tell me" rather than as "they agree" — never as
	// grounds to record a revision for the whole stack.
	CommitSHAs []string `json:"commit_shas,omitempty"`
}

// GetResourcesCommand is sent from the server to a worker to query Docker volumes
// and networks associated with a compose project.
type GetResourcesCommand struct {
	// CommandID correlates the response.
	CommandID string `json:"command_id"`

	// StackID is informational (used for logging on the worker side).
	StackID string `json:"stack_id"`

	// ProjectName is the persisted Docker Compose project identity.
	ProjectName string `json:"project_name"`
}

// VolumeInfo describes a Docker volume associated with a compose project, or
// a host bind mount used by one of its containers.
type VolumeInfo struct {
	Name       string            `json:"name"`
	DockerName string            `json:"docker_name"`
	Driver     string            `json:"driver"`
	Mountpoint string            `json:"mountpoint"`
	Scope      string            `json:"scope"`
	CreatedAt  string            `json:"created_at,omitempty"`
	SizeBytes  *int64            `json:"size_bytes,omitempty"`
	Options    map[string]string `json:"options,omitempty"`

	// Type is "volume" (a Docker-managed named volume, the default/zero
	// value for backward compatibility) or "bind" (a host path mounted
	// straight into a container - never appears in `docker volume ls`, so
	// it's discovered from container Mounts instead).
	Type string `json:"type,omitempty"`
	// Destination is the path inside the container where a bind mount is
	// mounted. Only populated when Type == "bind".
	Destination string `json:"destination,omitempty"`
}

// NetworkInfo describes a Docker network associated with a compose project.
type NetworkInfo struct {
	Name        string              `json:"name"`
	DockerName  string              `json:"docker_name"`
	ID          string              `json:"id,omitempty"`
	Driver      string              `json:"driver"`
	Scope       string              `json:"scope"`
	CreatedAt   string              `json:"created_at,omitempty"`
	Subnet      string              `json:"subnet,omitempty"`
	Gateway     string              `json:"gateway,omitempty"`
	IPAMConfigs []NetworkIPAMConfig `json:"ipam_configs,omitempty"`
	EnableIPv4  bool                `json:"enable_ipv4"`
	EnableIPv6  bool                `json:"enable_ipv6"`
	Internal    bool                `json:"internal"`
	Attachable  bool                `json:"attachable"`
	Ingress     bool                `json:"ingress"`
	ConfigOnly  bool                `json:"config_only"`
	Options     map[string]string   `json:"options,omitempty"`

	// External marks a network the project's containers are attached to but
	// don't own - i.e. a pre-existing network declared `external: true` in
	// compose, which never receives the com.docker.compose.project label.
	External bool `json:"external,omitempty"`
}

// NetworkIPAMConfig describes one address pool configured for a Docker network.
type NetworkIPAMConfig struct {
	Subnet       string            `json:"subnet,omitempty"`
	Gateway      string            `json:"gateway,omitempty"`
	IPRange      string            `json:"ip_range,omitempty"`
	AuxAddresses map[string]string `json:"aux_addresses,omitempty"`
}

// PortInfo describes a single port mapping for a container, derived from
// container.Summary.Ports. HostPort == 0 means the container port is
// exposed but not published to the host.
type PortInfo struct {
	ContainerPort uint16 `json:"container_port"`
	Protocol      string `json:"protocol"`
	HostIP        string `json:"host_ip,omitempty"`
	HostPort      uint16 `json:"host_port,omitempty"`
}

// GetResourcesResult is the JSON payload inside CommandResult.Output after a GetResourcesCommand.
type GetResourcesResult struct {
	Volumes  []VolumeInfo  `json:"volumes"`
	Networks []NetworkInfo `json:"networks"`
	// Partial is true when any part of the inventory could not be collected.
	// Empty lists with Partial false therefore mean the stack genuinely has no
	// discovered volumes/networks.
	Partial  bool     `json:"partial,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// ContainerActionCommand asks the worker to stop or restart a specific
// container after verifying it belongs to the WireOps stack.
type ContainerActionCommand struct {
	CommandID   string `json:"command_id"`
	StackID     string `json:"stack_id"`
	ProjectName string `json:"project_name"`
	ContainerID string `json:"container_id"`
}

// GetContainerStatsCommand queries the worker for CPU, memory, and network stats
// of a container after verifying it belongs to the WireOps stack.
type GetContainerStatsCommand struct {
	CommandID   string `json:"command_id"`
	StackID     string `json:"stack_id"`
	ProjectName string `json:"project_name"`
	ContainerID string `json:"container_id"`
}

// GetContainerLogsCommand queries the worker for the logs of a container
// after verifying it belongs to the WireOps stack.
type GetContainerLogsCommand struct {
	CommandID   string `json:"command_id"`
	StackID     string `json:"stack_id"`
	ProjectName string `json:"project_name"`
	ContainerID string `json:"container_id"`
	Tail        string `json:"tail"`
	Since       string `json:"since,omitempty"`
	Until       string `json:"until,omitempty"`
	Pattern     string `json:"pattern,omitempty"`
}

// ContainerLogsResult is the structured response from workers that support
// server-side filtering. The server remains compatible with older workers
// whose CommandResult.Output is the raw log string.
type ContainerLogsResult struct {
	Logs             string `json:"logs"`
	AppliedTail      string `json:"applied_tail"`
	AppliedSince     string `json:"applied_since,omitempty"`
	AppliedUntil     string `json:"applied_until,omitempty"`
	Pattern          string `json:"pattern,omitempty"`
	Truncated        bool   `json:"truncated,omitempty"`
	TruncationReason string `json:"truncation_reason,omitempty"`
}

// ExecCommand asks the worker to run one non-interactive command inside a
// container of a stack and report what it printed and how it ended.
//
// Unlike MsgTerminalOpen this is a normal request/response command: the worker
// runs it to completion and answers with a single CommandResult, so the caller
// needs no completion heuristic. It is deliberately not durable — an exec must
// never be replayed on reconnect.
type ExecCommand struct {
	CommandID   string `json:"command_id"`
	StackID     string `json:"stack_id"`
	ProjectName string `json:"project_name"`
	ContainerID string `json:"container_id"`
	// Cmd is the argv to execute. It is passed to the container's exec API
	// as-is, with no shell in between, so the caller decides whether a shell
	// is involved (e.g. ["/bin/sh", "-c", "..."]) instead of the protocol
	// assuming one.
	Cmd []string `json:"cmd"`
	// WorkingDir, User and Env are optional exec overrides.
	WorkingDir string   `json:"working_dir,omitempty"`
	User       string   `json:"user,omitempty"`
	Env        []string `json:"env,omitempty"`
	// TimeoutSeconds bounds how long the worker waits for the exec's output
	// before it gives up, closes the stream and reports TimedOut. Docker has
	// no exec-kill API, so the process itself may keep running inside the
	// container; this bounds the worker's wait, not the command's life. The
	// server bounds its own wait separately, with a grace period on top of
	// this one so the timed-out result still reaches the caller.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// ExecResult is the JSON payload inside CommandResult.Output after an
// ExecCommand, following the same convention as ProbeResult/InspectResult.
type ExecResult struct {
	// Stdout and Stderr are separate because the exec runs without a TTY —
	// the whole reason this command exists. ExitCode is the real status from
	// the container runtime, not inferred from the output.
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
	// TimedOut reports that the command was still running when the worker's
	// deadline passed; ExitCode is then meaningless and the streams hold
	// whatever had been written. StdoutTruncated/StderrTruncated report that
	// a stream hit the worker's byte cap.
	TimedOut        bool `json:"timed_out"`
	StdoutTruncated bool `json:"stdout_truncated,omitempty"`
	StderrTruncated bool `json:"stderr_truncated,omitempty"`
}

// terminalOpenCommandIDPrefix marks a CommandID as belonging to a
// TerminalOpenCommand — MsgTerminalOpen is dispatched fire-and-forget (not
// through the durable request/response path other commands use), so a
// worker-side rejection (draining/overloaded) arrives as an unsolicited
// MsgResult with no registered waiter. The server recognizes it by this
// prefix to still release the reservation and close out the stream instead
// of leaving the client hanging (see internal/worker/server.go's MsgResult
// handling and internal/routes.HandleTerminalOpenRejected).
const terminalOpenCommandIDPrefix = "terminal-open-"

// TerminalOpenCommandID builds the CommandID for a terminal-open dispatch to
// sessionID, and TerminalOpenSessionIDFromCommandID reverses it.
func TerminalOpenCommandID(sessionID string) string {
	return terminalOpenCommandIDPrefix + sessionID
}

// TerminalOpenSessionIDFromCommandID extracts sessionID from a CommandID
// built by TerminalOpenCommandID, reporting false if commandID isn't one.
func TerminalOpenSessionIDFromCommandID(commandID string) (string, bool) {
	if len(commandID) <= len(terminalOpenCommandIDPrefix) || commandID[:len(terminalOpenCommandIDPrefix)] != terminalOpenCommandIDPrefix {
		return "", false
	}
	return commandID[len(terminalOpenCommandIDPrefix):], true
}

// TerminalOpenCommand asks the worker to open an interactive exec session
// (docker exec, TTY attached) inside a container already verified to belong
// to the requesting WireOps stack.
type TerminalOpenCommand struct {
	CommandID   string `json:"command_id"`
	SessionID   string `json:"session_id"`
	StackID     string `json:"stack_id"`
	ProjectName string `json:"project_name"`
	ContainerID string `json:"container_id"`
	// Shell is the command to exec, e.g. ["/bin/bash"]. Worker falls back to
	// /bin/sh if unset or if the requested shell isn't present in the image.
	Shell []string `json:"shell,omitempty"`
	Rows  uint     `json:"rows,omitempty"`
	Cols  uint     `json:"cols,omitempty"`
}

// TerminalInputCommand carries raw keystroke bytes for an open session.
type TerminalInputCommand struct {
	SessionID string `json:"session_id"`
	// DataB64 is base64-encoded so arbitrary bytes survive JSON transport.
	DataB64 string `json:"data_b64"`
}

// TerminalResizeCommand notifies the worker's pty of a browser-side window resize.
type TerminalResizeCommand struct {
	SessionID string `json:"session_id"`
	Rows      uint   `json:"rows"`
	Cols      uint   `json:"cols"`
}

// TerminalCloseCommand asks the worker to terminate an open session.
type TerminalCloseCommand struct {
	SessionID string `json:"session_id"`
}

// TerminalOutputMessage is an unsolicited worker → server chunk of terminal
// output. Seq is per-session, monotonically increasing, letting the server
// detect gaps but not itself doing any reordering (delivery is in-order over
// a single WebSocket connection).
type TerminalOutputMessage struct {
	SessionID string `json:"session_id"`
	DataB64   string `json:"data_b64"`
	Seq       int64  `json:"seq"`
}

// TerminalClosedMessage reports that a session's exec process has exited,
// either on its own or because of a TerminalCloseCommand.
type TerminalClosedMessage struct {
	SessionID string `json:"session_id"`
	ExitCode  int    `json:"exit_code"`
	Error     string `json:"error,omitempty"`
}

// DiscoverProjectsCommand asks the worker to list Docker Compose projects on this
// host that are not managed by wireops (containers without the wireops.managed=true label).
type DiscoverProjectsCommand struct {
	CommandID string `json:"command_id"`
}

// DiscoveredProject describes a single compose project found on the worker host.
type DiscoveredProject struct {
	ProjectName string   `json:"project_name"`
	ComposePath string   `json:"compose_path"` // from com.docker.compose.project.working_dir label
	Services    []string `json:"services"`
}

// DiscoverProjectsResult is the JSON payload inside CommandResult.Output after
// a DiscoverProjectsCommand.
type DiscoverProjectsResult struct {
	Projects []DiscoveredProject `json:"projects"`
}

// ReadFileCommand asks the worker to read a file from its local filesystem and
// return the raw content as base64-encoded bytes. Only .yml/.yaml files are permitted.
type ReadFileCommand struct {
	CommandID string `json:"command_id"`
	Path      string `json:"path"`
}

// RunJobCommand is sent from the server to a worker to execute a one-shot
// docker run job. The worker starts the container asynchronously and immediately
// acks via CommandResult; the final outcome arrives as a JobCompletedMessage.
type RunJobCommand struct {
	// CommandID correlates the immediate ack response. Stable across
	// redelivery attempts of the same logical command.
	CommandID string `json:"command_id"`

	// MessageID identifies this specific delivery attempt of the envelope.
	MessageID string `json:"message_id,omitempty"`

	// DispatchedAt is the Unix millisecond timestamp when the server sent this command.
	DispatchedAt int64 `json:"dispatched_at,omitempty"`

	// JobRunID is the PocketBase record ID for the job_run being executed.
	JobRunID string `json:"job_run_id"`

	// Image is the Docker image to run (e.g. "alpine:latest").
	Image string `json:"image"`

	// Command is the command + args passed after the image.
	Command []string `json:"command"`

	// Env holds KEY=VALUE pairs injected into the container environment.
	Env map[string]string `json:"env,omitempty"`

	// RepositoryID is used to inject the dev.wireops.repository.id label.
	RepositoryID string `json:"repository_id,omitempty"`

	// RepositoryBranch is used to inject the dev.wireops.repository.branch label.
	RepositoryBranch string `json:"repository_branch,omitempty"`

	// RepositoryFile is used to inject the dev.wireops.repository.file label.
	RepositoryFile string `json:"repository_file,omitempty"`

	// CommitSHA is used to inject the dev.wireops.repository.commit_sha label.
	CommitSHA string `json:"commit_sha,omitempty"`

	// JobName is used to inject the dev.wireops.job.name label.
	JobName string `json:"job_name,omitempty"`

	// Volumes are passed as -v to docker run (e.g. host:container or host:container:ro).
	Volumes []string `json:"volumes,omitempty"`

	// Network is the name of an existing Docker network; passed as --network <name>.
	Network string `json:"network,omitempty"`

	// CPUs is the limit for CPU resources (e.g. "0.5" or "2"). Passed to docker run as --cpus.
	CPUs string `json:"cpus,omitempty"`

	// MemoryLimit is the limit for Memory resources (e.g. "512m" or "1g"). Passed to docker run as --memory.
	MemoryLimit string `json:"memory_limit,omitempty"`

	// TimeoutSeconds is the time limit for the container run (in seconds).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`

	// ConfigFiles are job.yaml `configs:` entries, resolved server-side from
	// the git repository and shipped plain so the worker (which has no repo
	// access) can materialize them to disk and bind-mount them read-only.
	// Unlike DeployCommand's compose stacks (which embed content directly
	// into the rendered compose YAML's native `configs:` element), `docker
	// run` has no equivalent, so the full spec travels here.
	ConfigFiles []ConfigFileSpec `json:"config_files,omitempty"`

	// RegistryAuthB64 and InsecureRegistries mirror DeployCommand's fields
	// of the same name — see DeployCommand for details.
	RegistryAuthB64    string   `json:"registry_auth_b64,omitempty"`
	InsecureRegistries []string `json:"insecure_registries,omitempty"`
}

// ConfigFileSpec is a single resolved config file for a RunJobCommand.
// Target is always the base target declared in job.yaml (never pre-joined
// with RelPath) — when a job.yaml entry's source is a directory, every file
// under it arrives as one ConfigFileSpec sharing Name and Target, each with
// its own RelPath; the worker groups specs by Name and, when any RelPath is
// set, bind-mounts the whole materialized directory at Target once instead
// of mounting each file individually.
type ConfigFileSpec struct {
	Name       string `json:"name"`
	RelPath    string `json:"rel_path,omitempty"`
	Target     string `json:"target"`
	Mode       string `json:"mode,omitempty"`
	ContentB64 string `json:"content_b64"`
}

// BuildDockerRunArgs assembles the docker run argument list for this job command.
func (cmd *RunJobCommand) BuildDockerRunArgs() []string {
	args := []string{"run"}
	// Force ephemeral containers: always remove after execution.
	args = append(args, "--rm")
	args = append(args, "--name", "wireops-job-"+cmd.JobRunID)

	// Inject CPU and Memory limits
	if cmd.CPUs != "" {
		args = append(args, "--cpus", cmd.CPUs)
	}
	if cmd.MemoryLimit != "" {
		args = append(args, "-m", cmd.MemoryLimit)
	}

	// Inject standard labels
	args = append(args, "-l", "dev.wireops.managed=true")
	if cmd.RepositoryID != "" {
		args = append(args, "-l", "dev.wireops.repository.id="+cmd.RepositoryID)
	}
	if cmd.RepositoryBranch != "" {
		args = append(args, "-l", "dev.wireops.repository.branch="+cmd.RepositoryBranch)
	}
	if cmd.RepositoryFile != "" {
		args = append(args, "-l", "dev.wireops.repository.file="+cmd.RepositoryFile)
	}
	if cmd.CommitSHA != "" {
		args = append(args, "-l", "dev.wireops.repository.commit_sha="+cmd.CommitSHA)
	}
	if cmd.JobName != "" {
		args = append(args, "-l", "dev.wireops.job.name="+cmd.JobName)
	}

	for k, v := range cmd.Env {
		args = append(args, "-e", k+"="+v)
	}
	for _, v := range cmd.Volumes {
		args = append(args, "-v", v)
	}
	if cmd.Network != "" {
		args = append(args, "--network", cmd.Network)
	}
	args = append(args, cmd.Image)
	args = append(args, cmd.Command...)
	return args
}

// KillJobCommand tells the worker to stop a running job container.
// The worker runs `docker stop wireops-job-<JobRunID>`. The container exit will
// trigger the existing RunJob completion flow and send JobCompletedMessage.
type KillJobCommand struct {
	CommandID string `json:"command_id"`
	JobRunID  string `json:"job_run_id"`
}

// JobCompletedMessage is sent from the worker to the server when a job container
// exits. It is an unsolicited push message, not a reply to a specific command.
type JobCompletedMessage struct {
	MessageID string `json:"message_id,omitempty"`
	// JobRunID matches the job_run record on the server.
	JobRunID string `json:"job_run_id"`

	// Success is true when the container exited with code 0.
	Success bool `json:"success"`

	// Output is the combined stdout+stderr from the container.
	Output string `json:"output"`

	// DurationMs is the wall-clock time from container start to exit.
	DurationMs int64 `json:"duration_ms"`

	// QueueTimeMs is the worker-calculated queue time in milliseconds.
	QueueTimeMs int64 `json:"queue_time_ms,omitempty"`

	// ExecutionTimeMs is the worker-calculated execution time in milliseconds.
	ExecutionTimeMs int64 `json:"execution_time_ms,omitempty"`
}

// CommandOutputMessage is an unsolicited push message sent from the worker to
// the server while a compose command (deploy/redeploy/teardown) is running.
// It carries one incremental line of stdout/stderr for live-tailing in the UI.
// It is not a reply to a specific command and does not replace CommandResult —
// the final CommandResult.Output remains the authoritative, persisted record.
type CommandOutputMessage struct {
	MessageID string `json:"message_id,omitempty"`
	// CommandID correlates this line with the deploy/redeploy/teardown command.
	CommandID string `json:"command_id"`
	// StackID lets the server fan this out to the right stack's subscribers
	// without needing to look up the command first.
	StackID string `json:"stack_id"`
	// Phase is the deploy phase this line belongs to (e.g. "compose_up").
	Phase string `json:"phase,omitempty"`
	// Line is a single line of stdout/stderr, already redacted of known secrets.
	Line string `json:"line"`
	// Seq is a per-command monotonically increasing sequence number, used by
	// the server to detect gaps/reordering from transport retries.
	Seq int64 `json:"seq"`
}

type AckMessage struct {
	MessageID string `json:"message_id"`
}

// HeartbeatPayload is the optional body sent inside a MsgHeartbeat envelope.
// ActiveJobRunIDs lists the job_run IDs whose containers are still running on
// this worker — the server uses this as a liveness signal.
type HeartbeatPayload struct {
	ActiveJobRunIDs []string       `json:"active_job_run_ids,omitempty"`
	WorkerInfo      *WorkerInfo    `json:"worker_info,omitempty"`
	Telemetry       *TelemetryInfo `json:"telemetry,omitempty"`
}

type WorkerInfo struct {
	Version        string   `json:"version,omitempty"`
	DockerVersion  string   `json:"docker_version"`
	ComposeVersion string   `json:"compose_version"`
	OS             string   `json:"os"`
	Arch           string   `json:"arch"`
	Capabilities   []string `json:"capabilities,omitempty"`
	// HeavyConcurrency is how many heavy commands (deploy/redeploy/teardown
	// and one-shot jobs) this worker runs at once — cap(HeavySemaphore), set
	// by WORKER_HEAVY_CONCURRENCY. Omitted by workers older than this field.
	HeavyConcurrency int `json:"heavy_concurrency,omitempty"`
}

type TelemetryInfo struct {
	CPUUsagePercent    float64 `json:"cpu_usage_percent"`
	MemoryUsagePercent float64 `json:"memory_usage_percent"`
	DiskUsagePercent   float64 `json:"disk_usage_percent"`
	DockerOnline       bool    `json:"docker_online"`
	// ActiveHeavy / QueuedHeavy are the live occupancy of the heavy
	// (deploy) semaphore at heartbeat time: how many slots are busy and how
	// many commands are waiting for one. Static capacity lives in
	// WorkerInfo.HeavyConcurrency.
	ActiveHeavy int `json:"active_heavy"`
	QueuedHeavy int `json:"queued_heavy"`
}

type CancelCommand struct {
	CommandID       string `json:"command_id"`
	TargetCommandID string `json:"target_command_id"`
}

type GetMetricsCommand struct {
	CommandID string `json:"command_id"`
}

type GetMetricsResult struct {
	CommandID string `json:"command_id"`
	Metrics   string `json:"metrics"`
}
