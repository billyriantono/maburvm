package queue

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	vmimport "github.com/maburvm/panel/internal/agent/import"
	panelclient "github.com/maburvm/panel/internal/panel/client"
	"github.com/maburvm/panel/internal/panel/repository"
	"github.com/maburvm/panel/internal/shared/grpc/pb/api/proto"
	"github.com/maburvm/panel/internal/shared/models"
	sharedstorage "github.com/maburvm/panel/internal/shared/storage"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

// JobStatus represents the status of a job
type JobStatus string

const (
	JobStatusPending    JobStatus = "pending"
	JobStatusProcessing JobStatus = "processing"
	JobStatusCompleted  JobStatus = "completed"
	JobStatusFailed     JobStatus = "failed"
	JobStatusDead       JobStatus = "dead"
)

// JobRecord tracks job status in the database
type JobRecord struct {
	ID          string `gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	JobType     string `gorm:"type:varchar(50);not null"`
	JobID       string `gorm:"type:varchar(100);not null;index"`
	ResourceID  string `gorm:"type:varchar(100);index"`
	Status      string `gorm:"type:varchar(20);not null"`
	Attempts    int    `gorm:"type:integer;default:0"`
	MaxAttempts int    `gorm:"type:integer;default:3"`
	ErrorMsg    string `gorm:"type:text"`
	StartedAt   *time.Time
	CompletedAt *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
	DeletedAt   gorm.DeletedAt `gorm:"index"`
}

// TableName specifies the table name for JobRecord
func (JobRecord) TableName() string {
	return "job_records"
}

// MetricsCollector collects job metrics
type MetricsCollector struct {
	mu               sync.RWMutex
	jobsProcessed    int64
	jobsFailed       int64
	jobsRetried      int64
	jobsDead         int64
	totalLatency     time.Duration
	latencyByJobType map[string]time.Duration
}

// NewMetricsCollector creates a new metrics collector
func NewMetricsCollector() *MetricsCollector {
	return &MetricsCollector{
		latencyByJobType: make(map[string]time.Duration),
	}
}

// RecordJobProcessed records a successfully processed job
func (m *MetricsCollector) RecordJobProcessed(jobType string, latency time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobsProcessed++
	m.totalLatency += latency
	m.latencyByJobType[jobType] += latency
}

// RecordJobFailed records a failed job
func (m *MetricsCollector) RecordJobFailed() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobsFailed++
}

// RecordJobRetried records a job retry
func (m *MetricsCollector) RecordJobRetried() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobsRetried++
}

// RecordJobDead records a job moved to dead queue
func (m *MetricsCollector) RecordJobDead() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobsDead++
}

// GetMetrics returns current metrics
func (m *MetricsCollector) GetMetrics() (processed, failed, retried, dead int64, avgLatency time.Duration) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.jobsProcessed > 0 {
		avgLatency = m.totalLatency / time.Duration(m.jobsProcessed)
	}
	return m.jobsProcessed, m.jobsFailed, m.jobsRetried, m.jobsDead, avgLatency
}

// AgentClient provides gRPC client for node agent communication
type AgentClient struct {
	mu          sync.RWMutex
	clients     map[string]pb.NodeAgentClient
	connections map[string]*grpc.ClientConn
	timeout     time.Duration
}

// NewAgentClient creates a new agent client manager
func NewAgentClient() *AgentClient {
	return &AgentClient{
		clients:     make(map[string]pb.NodeAgentClient),
		connections: make(map[string]*grpc.ClientConn),
		timeout:     30 * time.Second,
	}
}

// GetClient returns a gRPC client for the specified node
func (c *AgentClient) GetClient(nodeID, nodeAddress string) (pb.NodeAgentClient, error) {
	// Cache by node ID (the pin identity), not the address, so a node keeps its
	// pinned connection even if its address representation varies.
	c.mu.RLock()
	client, exists := c.clients[nodeID]
	c.mu.RUnlock()

	if exists {
		return client, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Double-check after acquiring write lock
	if client, exists := c.clients[nodeID]; exists {
		return client, nil
	}

	// Create new connection
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	// Pin the agent's self-signed cert (TOFU-then-verify) via the process-wide pin
	// store — the SAME primitive the panel-client path uses. This carries the
	// node's bearer token + VM secrets, so a bare InsecureSkipVerify would let an
	// on-path attacker impersonate a node and steal them.
	creds := panelclient.NodeTLSCredentials(nodeID, nodeAddress)
	conn, err := grpc.DialContext(ctx, nodeAddress+":50051",
		grpc.WithTransportCredentials(creds),
		grpc.WithBlock(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to agent at %s: %w", nodeAddress, err)
	}

	client = pb.NewNodeAgentClient(conn)
	c.clients[nodeID] = client
	c.connections[nodeID] = conn

	return client, nil
}

// Close closes all connections
func (c *AgentClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	for addr, conn := range c.connections {
		if err := conn.Close(); err != nil {
			slog.Default().Error("failed to close connection", "address", addr, "error", err)
		}
	}

	c.clients = make(map[string]pb.NodeAgentClient)
	c.connections = make(map[string]*grpc.ClientConn)

	return nil
}

// WorkerContext holds shared dependencies for workers
type WorkerContext struct {
	DB           *gorm.DB
	VMRepo       *repository.VMRepository
	NodeRepo     *repository.NodeRepository
	TemplateRepo *repository.TemplateRepository
	NetworkRepo  *repository.NetworkRepository
	IPAMRepo     *repository.IPAMRepository
	AgentClient  *AgentClient
	Metrics      *MetricsCollector
}

// Global worker context (set during initialization)
var globalWorkerContext *WorkerContext

// SetWorkerContext sets the global worker context
func SetWorkerContext(ctx *WorkerContext) {
	globalWorkerContext = ctx
}

// JobManager handles job status updates
type JobManager struct {
	db *gorm.DB
}

// NewJobManager creates a new job manager
func NewJobManager(db *gorm.DB) *JobManager {
	return &JobManager{db: db}
}

// CreateJobRecord creates a new job record
func (jm *JobManager) CreateJobRecord(ctx context.Context, jobType, jobID, resourceID string, maxAttempts int) (*JobRecord, error) {
	record := &JobRecord{
		JobType:     jobType,
		JobID:       jobID,
		ResourceID:  resourceID,
		Status:      string(JobStatusPending),
		MaxAttempts: maxAttempts,
	}

	if err := jm.db.WithContext(ctx).Create(record).Error; err != nil {
		return nil, err
	}

	return record, nil
}

// UpdateJobStatus updates job status
func (jm *JobManager) UpdateJobStatus(ctx context.Context, jobID string, status JobStatus, errorMsg string) error {
	updates := map[string]interface{}{
		"status":    string(status),
		"error_msg": errorMsg,
	}

	switch status {
	case JobStatusProcessing:
		now := time.Now()
		updates["started_at"] = &now
		updates["attempts"] = gorm.Expr("attempts + 1")
	case JobStatusCompleted, JobStatusFailed, JobStatusDead:
		now := time.Now()
		updates["completed_at"] = &now
	}

	return jm.db.WithContext(ctx).Model(&JobRecord{}).Where("job_id = ?", jobID).Updates(updates).Error
}

// GetJobRecord retrieves a job record by job ID
func (jm *JobManager) GetJobRecord(ctx context.Context, jobID string) (*JobRecord, error) {
	var record JobRecord
	if err := jm.db.WithContext(ctx).Where("job_id = ?", jobID).First(&record).Error; err != nil {
		return nil, err
	}
	return &record, nil
}

// IsRetryableError determines if an error is retryable
func IsRetryableError(err error) bool {
	if err == nil {
		return false
	}

	st, ok := status.FromError(err)
	if !ok {
		return true // Non-gRPC errors are generally retryable
	}

	switch st.Code() {
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted:
		return true
	case codes.Internal, codes.Unknown:
		return true
	default:
		return false
	}
}

// CalculateBackoff calculates exponential backoff with jitter
func CalculateBackoff(attempt int, baseDelay, maxDelay time.Duration) time.Duration {
	delay := baseDelay * time.Duration(1<<uint(attempt))
	if delay > maxDelay {
		delay = maxDelay
	}

	// Add jitter (±25%)
	jitter := time.Duration(float64(delay) * 0.25 * (2.0*float64(time.Now().UnixNano()%1000)/1000.0 - 1.0))
	return delay + jitter
}

// VMOperationWorker handles VM lifecycle operations
// Queue: critical (20 workers)
// VMDoneHook, when set, is called once a VM has been created or reinstalled
// and started. The panel sets it at start-up to email the owner; it is a
// variable because this package cannot import the panel's services.
var VMDoneHook func(ctx context.Context, vmID string, op VMOperationType)

type VMOperationWorker struct {
	river.WorkerDefaults[VMOperationJob]
	logger      *slog.Logger
	jobManager  *JobManager
	agentClient *AgentClient
	metrics     *MetricsCollector
}

// NewVMOperationWorker creates a new VM operation worker
func NewVMOperationWorker(logger *slog.Logger) *VMOperationWorker {
	w := &VMOperationWorker{
		logger: logger,
	}

	if globalWorkerContext != nil {
		w.jobManager = NewJobManager(globalWorkerContext.DB)
		w.agentClient = globalWorkerContext.AgentClient
		w.metrics = globalWorkerContext.Metrics
	}

	return w
}

// agentAuthContext attaches the node's auth token and id to the outgoing gRPC
// context so the agent's auth interceptor accepts the call. Without this every
// queued VM command is rejected as Unauthenticated.
func agentAuthContext(ctx context.Context, node *models.Node) context.Context {
	if node == nil || node.Token == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+node.Token, "x-node-id", node.ID)
}

// attachISORef is the image reference an attach-ISO job sends its node. Only a
// job that says the operator chose the ISO is sent as given; any other, one
// queued before the marker existed included, is sent as a customer's URL.
func attachISORef(imagePath, isoSource string) string {
	if isoSource == ISOSourceOperator {
		return imagePath
	}
	return models.CustomerISORef(imagePath)
}

// commandConfig is what a job's params tell the node: the VM's config, and
// where its disk goes.
type commandConfig struct {
	Config             *pb.VMConfig
	PoolPath, PoolType string
	// ObjectStore asks for the backup destination named Destination ("" is the
	// default) to be sent along.
	ObjectStore bool
	Destination string
}

// buildCommandConfig turns the params of a create, reinstall, resize, password
// or ISO job into what the node is sent. Params that cannot be read give an
// empty result, as a job without params does; a password that cannot be
// opened is an error.
func buildCommandConfig(ctx context.Context, logger *slog.Logger, vm *models.VM, op VMOperationType, raw json.RawMessage) (commandConfig, error) {
	var out commandConfig
	var params struct {
		Hostname      string            `json:"hostname"`
		ImagePath     string            `json:"image_path"`
		RootPassword  string            `json:"root_password"`
		VNCPort       int               `json:"vnc_port"`
		VNCPassword   string            `json:"vnc_password"`
		IPAddress     string            `json:"ip_address"`
		Gateway       string            `json:"gateway"`
		Netmask       int               `json:"netmask"`
		Bridge        string            `json:"bridge"`
		VLANID        int               `json:"vlan_id"`
		BandwidthMbps int               `json:"bandwidth_mbps"`
		MACAddress    string            `json:"mac_address"`
		CPUModel      string            `json:"cpu_model"`
		SSHPublicKey  string            `json:"ssh_public_key"`
		UserData      string            `json:"user_data"`
		Metadata      map[string]string `json:"metadata"`
		IPv6Prefix    string            `json:"ipv6_prefix"`
		IPv6Address   string            `json:"ipv6_address"`
		IPv6Gateway   string            `json:"ipv6_gateway"`
		// PoolPath is the storage pool the panel placed this VM in. Empty
		// leaves the choice to the node, which defaults to its root
		// filesystem — fine as a fallback, wrong as a destination.
		PoolPath string `json:"pool_path"`
		// PoolType is the type of that pool: a directory, or LVM.
		PoolType string `json:"pool_type"`
		// ISOSource is ISOSourceOperator when the operator chose the ISO
		// being attached. Anything else is treated as a customer's URL.
		ISOSource string `json:"iso_source"`
		// ObjectStore asks for the panel's backup destination to be sent
		// along, for a disk restored from a backup kept there.
		ObjectStore bool `json:"object_store"`
		// BackupDestinationID names that destination; empty is the default.
		BackupDestinationID string `json:"backup_destination_id"`
		// RestoreDisks are a backup's data disks, for a VM restored from it.
		RestoreDisks []models.BackupDisk `json:"restore_disks"`
		// RestoreLayers (primary disk) and RestoreDiskLayers (by target) are
		// the images an incremental backup is built on, the full one first.
		RestoreLayers     []models.BackupDisk            `json:"restore_layers"`
		RestoreDiskLayers map[string][]models.BackupDisk `json:"restore_disk_layers"`
		// Hardware is the VM's hardware profile (create, and a dedicated
		// VM's cores on resize); nil for a plain VM.
		Hardware *models.Hardware `json:"hardware"`
	}

	if err := json.Unmarshal(raw, &params); err != nil {
		logger.ErrorContext(ctx, "failed to parse VM params", "error", err)
		return out, nil
	}
	// Passwords ride in the job encrypted; a job queued before that is plaintext.
	root, rerr := models.OpenSecret(params.RootPassword)
	vncPass, verr := models.OpenSecret(params.VNCPassword)
	if err := errors.Join(rerr, verr); err != nil {
		return out, fmt.Errorf("the job's password cannot be decrypted: %w", err)
	}
	params.RootPassword, params.VNCPassword = root, vncPass
	out.PoolPath, out.PoolType = params.PoolPath, params.PoolType
	out.ObjectStore, out.Destination = params.ObjectStore, params.BackupDestinationID
	metadata := params.Metadata
	if metadata == nil {
		metadata = map[string]string{}
	}
	// The proto VMConfig has no dedicated VNC-port / VLAN fields, so carry
	// them to the agent through the metadata map.
	metadata["vnc_port"] = strconv.Itoa(params.VNCPort)
	metadata["vlan_id"] = strconv.Itoa(params.VLANID)
	if params.Hostname != "" {
		metadata["hostname"] = params.Hostname
	}
	// CPU model (empty → the agent defaults to host-passthrough).
	if params.CPUModel != "" {
		metadata["cpu_model"] = params.CPUModel
	}

	imageID := params.ImagePath
	if op == VMOpAttachISO {
		imageID = attachISORef(params.ImagePath, params.ISOSource)
	}

	swapMb := int64(0)
	if vm.Resources.Swap != nil {
		swapMb = int64(*vm.Resources.Swap)
	}
	// The resolvers come from the pools, read now: a pool edited since
	// the enqueue is what the guest should get.
	var dns, v6dns []string
	mtu := 0
	if opDB := workerDB(); opDB != nil && params.IPAddress != "" {
		facts := vmAddressFacts(ctx, opDB, vm.ID)[hostIP(params.IPAddress)]
		dns, mtu = facts.DNS, facts.MTU
		v6dns, _ = vmIPv6Facts(ctx, opDB, vm.ID)
	}
	if len(v6dns) == 0 {
		v6dns = ipv6DNSFor(params.IPv6Prefix)
	}

	out.Config = &pb.VMConfig{
		Resources: &pb.VMResources{
			Vcpus:                int32(vm.Resources.CPU),
			MemoryMb:             int64(vm.Resources.RAM),
			DiskGb:               int64(vm.Resources.Disk),
			SwapMb:               swapMb,
			NetworkBandwidthMbps: int32(params.BandwidthMbps),
			Limits:               LimitsProto(vm.Limits.WithThrottle(vm.Throttle)),
		},
		ImageId:       imageID,
		SshPublicKey:  params.SSHPublicKey,
		UserData:      params.UserData,
		Metadata:      metadata,
		VncEnabled:    true,
		VncPassword:   params.VNCPassword,
		RootPassword:  params.RootPassword,
		RestoreDisks:  restoreDisksProto(params.RestoreDisks, params.RestoreDiskLayers),
		RestoreLayers: layersProto(params.RestoreLayers),
		Hardware:      HardwareProto(params.Hardware),
		NetworkConfig: &pb.VMNetworkConfig{
			Interfaces: []*pb.NetworkInterface{
				{
					Name:        "eth0",
					Type:        pb.NetworkInterfaceType_NETWORK_INTERFACE_TYPE_BRIDGE,
					BridgeName:  params.Bridge,
					MacAddress:  params.MACAddress,
					IpAddress:   params.IPAddress,
					Netmask:     int32(params.Netmask),
					Gateway:     params.Gateway,
					UseDhcp:     params.IPAddress == "",
					Ipv6Prefix:  params.IPv6Prefix,
					Ipv6Address: params.IPv6Address,
					Ipv6Gateway: params.IPv6Gateway,
					Ipv6Dns:     v6dns,
					Dns:         dns,
					Mtu:         int32(mtu),
				},
			},
			BandwidthLimits: &pb.BandwidthLimit{
				IngressRateMbps: int32(params.BandwidthMbps),
				EgressRateMbps:  int32(params.BandwidthMbps),
			},
		},
	}
	return out, nil
}

// Work runs a VM operation. When a create or reinstall fails on its last try,
// for whatever reason, the VM is marked failed: nothing will retry it, and it
// must not sit at "creating" for good.
func (w *VMOperationWorker) Work(ctx context.Context, job *river.Job[VMOperationJob]) error {
	err := w.run(ctx, job)
	op := job.Args.Operation
	if (op == VMOpCreate || op == VMOpRebuild) && tryFailed(ctx.Err(), err) &&
		(isJobCancel(err) || lastTry(job.JobRow)) && globalWorkerContext != nil {
		if uerr := globalWorkerContext.VMRepo.UpdateStatus(context.WithoutCancel(ctx), job.Args.VMID, models.VMStatusError); uerr != nil {
			w.logger.ErrorContext(ctx, "could not mark the VM failed", "vm_id", job.Args.VMID, "error", uerr)
		}
	}
	return err
}

func (w *VMOperationWorker) run(ctx context.Context, job *river.Job[VMOperationJob]) error {
	startTime := time.Now()
	jobID := fmt.Sprintf("%d", job.ID)

	w.logger.InfoContext(ctx, "processing VM operation",
		"job_id", jobID,
		"vm_id", job.Args.VMID,
		"operation", job.Args.Operation,
		"node_id", job.Args.NodeID,
		"attempt", job.Attempt,
	)

	// Validate operation type
	if err := ValidateVMOperation(job.Args.Operation); err != nil {
		w.logger.ErrorContext(ctx, "invalid VM operation",
			"error", err,
			"operation", job.Args.Operation,
		)
		return river.JobCancel(fmt.Errorf("invalid operation: %w", err))
	}

	// Get dependencies
	if globalWorkerContext == nil {
		return fmt.Errorf("worker context not initialized")
	}

	vmRepo := globalWorkerContext.VMRepo
	nodeRepo := globalWorkerContext.NodeRepo

	// Get VM details
	vm, err := vmRepo.GetByID(ctx, job.Args.VMID)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get VM",
			"error", err,
			"vm_id", job.Args.VMID,
		)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// A delete whose row is gone has nothing left to do; any other
			// operation on a VM that no longer exists never will.
			if job.Args.Operation == VMOpDelete {
				return nil
			}
			return river.JobCancel(fmt.Errorf("the VM no longer exists: %w", err))
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}

	// A move between nodes owns the VM until it ends; after it, the VM's
	// node is the one to talk to, not the one the job was queued for. A restore
	// owns its disks: a start queued before it must not boot the VM under it.
	if job.Args.Operation != VMOpConfigureNetwork && (MigrationActive(ctx, vm.ID) || RestoreActive(ctx, globalWorkerContext.DB, vm.ID)) {
		return river.JobSnooze(30 * time.Second)
	}

	// Get node details
	node, err := nodeRepo.GetByID(ctx, currentNode(vm, job.Args.NodeID))
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get node",
			"error", err,
			"node_id", job.Args.NodeID,
		)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return river.JobCancel(fmt.Errorf("the VM's node no longer exists: %w", err))
		}
		return fmt.Errorf("failed to get node: %w", err)
	}

	if node.Status != models.NodeStatusActive {
		return fmt.Errorf("node %s is not active (status: %s)", node.ID, node.Status)
	}

	// Get gRPC client for node
	client, err := w.agentClient.GetClient(node.ID, node.IPAddress)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get agent client",
			"error", err,
			"node_address", node.IPAddress,
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return err
	}

	// Handle network config operations separately (use ApplyNetworkConfig RPC)
	if job.Args.Operation == VMOpConfigureNetwork {
		return w.handleConfigureNetwork(ctx, client, node, vm, job)
	}

	// Map operation type to gRPC command
	var command pb.VMCommandType
	switch job.Args.Operation {
	case VMOpCreate:
		command = pb.VMCommandType_VM_COMMAND_TYPE_CREATE
	case VMOpStart:
		command = pb.VMCommandType_VM_COMMAND_TYPE_START
	case VMOpStop:
		command = pb.VMCommandType_VM_COMMAND_TYPE_STOP
		// A force stop is queued as a stop with "force" (ExecuteLifecycleCommand).
		var p struct {
			Force bool `json:"force"`
		}
		if json.Unmarshal(job.Args.Params, &p) == nil && p.Force {
			command = pb.VMCommandType_VM_COMMAND_TYPE_FORCE_STOP
		}
	case VMOpRestart:
		command = pb.VMCommandType_VM_COMMAND_TYPE_RESTART
	case VMOpDelete:
		command = pb.VMCommandType_VM_COMMAND_TYPE_DESTROY
	case VMOpSuspend:
		command = pb.VMCommandType_VM_COMMAND_TYPE_PAUSE
	case VMOpUnsuspend:
		command = pb.VMCommandType_VM_COMMAND_TYPE_RESUME
	case VMOpRebuild:
		command = pb.VMCommandType_VM_COMMAND_TYPE_REBUILD
	case VMOpResize:
		command = pb.VMCommandType_VM_COMMAND_TYPE_RESIZE
	case VMOpResetPassword:
		command = pb.VMCommandType_VM_COMMAND_TYPE_RESET_PASSWORD
	case VMOpAttachISO:
		command = pb.VMCommandType_VM_COMMAND_TYPE_ATTACH_ISO
	case VMOpDetachISO:
		command = pb.VMCommandType_VM_COMMAND_TYPE_DETACH_ISO
	case VMOpRescue:
		command = pb.VMCommandType_VM_COMMAND_TYPE_RESCUE
	case VMOpUnrescue:
		command = pb.VMCommandType_VM_COMMAND_TYPE_UNRESCUE
	default:
		return fmt.Errorf("unsupported operation: %s", job.Args.Operation)
	}

	// Build VM config from params
	var vmConfig *pb.VMConfig
	// Where the panel decided this VM's disk should live. Threaded separately
	// from VMConfig because it describes placement on the node, not the shape of
	// the machine.
	var poolPath, poolType string
	// Set when the disk is a backup in the panel's destination: the node is
	// then given the destination to read it from.
	var wantsObjectStore bool
	var restoreDestination string
	needsConfig := job.Args.Operation == VMOpCreate || job.Args.Operation == VMOpRebuild ||
		job.Args.Operation == VMOpResize || job.Args.Operation == VMOpResetPassword ||
		job.Args.Operation == VMOpAttachISO || job.Args.Operation == VMOpRescue
	if len(job.Args.Params) > 0 && needsConfig {
		cc, err := buildCommandConfig(ctx, w.logger, vm, job.Args.Operation, job.Args.Params)
		if err != nil {
			vmRepo.UpdateStatus(ctx, vm.ID, models.VMStatusError)
			return river.JobCancel(err)
		}
		vmConfig, poolPath, poolType = cc.Config, cc.PoolPath, cc.PoolType
		wantsObjectStore, restoreDestination = cc.ObjectStore, cc.Destination
	}

	// For START, carry just the pool's current bridge so the agent can self-heal
	// a stale NIC <source bridge> before booting. We deliberately don't build a
	// full config — starting an already-defined domain needs no image/resources.
	if job.Args.Operation == VMOpStart && len(job.Args.Params) > 0 {
		var p struct {
			Bridge string `json:"bridge"`
		}
		if err := json.Unmarshal(job.Args.Params, &p); err == nil && p.Bridge != "" {
			vmConfig = &pb.VMConfig{
				NetworkConfig: &pb.VMNetworkConfig{
					Interfaces: []*pb.NetworkInterface{{
						Name:       "eth0",
						Type:       pb.NetworkInterfaceType_NETWORK_INTERFACE_TYPE_BRIDGE,
						BridgeName: p.Bridge,
					}},
				},
			}
		}
	}

	// DETACH_ISO names the drive it empties when it is not the first.
	if job.Args.Operation == VMOpDetachISO && len(job.Args.Params) > 0 {
		var p struct {
			Metadata map[string]string `json:"metadata"`
		}
		if err := json.Unmarshal(job.Args.Params, &p); err == nil && len(p.Metadata) > 0 {
			vmConfig = &pb.VMConfig{Metadata: p.Metadata}
		}
	}

	// Track a delete as a multi-step operation so the UI can show progress and
	// whether it actually finished (delete = destroy on host → release IP/network
	// → remove records). Best-effort: never blocks the real work.
	var deleteOpID string
	var opDB *gorm.DB
	if globalWorkerContext != nil {
		opDB = globalWorkerContext.DB
	}
	if job.Args.Operation == VMOpDelete {
		// Two steps, because two are reported: destroy on the host, then release
		// the addressing and records. Declaring three left the last one forever
		// unaccounted for, which is what made a finished delete look unfinished.
		deleteOpID = startVMOperation(ctx, opDB, vm.ID, "delete", "Destroying VM & disk on host", 2)
	}

	// CREATE provisions the disk before it answers: for a plain template that is
	// seconds, but creating from a stored image first downloads a multi-GB object
	// and then clones it, which routinely runs past five minutes. The call used to
	// inherit the client's 30s default and time out mid-clone — leaving a partial
	// disk that made every later retry fail with "disk already exists", so the VM
	// could never be provisioned at all.
	timeout := 5 * time.Minute
	if command == pb.VMCommandType_VM_COMMAND_TYPE_RESCUE || command == pb.VMCommandType_VM_COMMAND_TYPE_RESET_PASSWORD {
		// A rescue fetches and prepares an image; an offline reset edits a disk.
		timeout = 30 * time.Minute
	}
	if command == pb.VMCommandType_VM_COMMAND_TYPE_CREATE {
		timeout = time.Hour
		// A backup is a whole disk, downloaded before the node answers.
		if restoresBackup(vmConfig) {
			timeout = diskTransferTimeout
		}
	}
	cmdCtx, cancelCmd := context.WithTimeout(ctx, timeout)
	defer cancelCmd()

	// Execute VM command via gRPC
	req := &pb.VMCommandRequest{
		VmId:           vm.ID,
		Command:        command,
		Config:         vmConfig,
		TimeoutSeconds: int32(timeout.Seconds()),
		PoolPath:       poolPath,
		PoolType:       poolType,
	}
	// A logical volume is grown or removed only inside a pool registered here.
	if command == pb.VMCommandType_VM_COMMAND_TYPE_RESIZE || command == pb.VMCommandType_VM_COMMAND_TYPE_DESTROY {
		req.LvmPools = nodeLVMPools(ctx, opDB, node.ID)
	}
	if command == pb.VMCommandType_VM_COMMAND_TYPE_DESTROY && len(job.Args.Params) > 0 {
		var p struct {
			RemoveForeignVolumes bool `json:"remove_foreign_volumes"`
		}
		_ = json.Unmarshal(job.Args.Params, &p)
		req.RemoveForeignVolumes = p.RemoveForeignVolumes
	}
	if wantsObjectStore {
		store, _, serr := panelObjectStore(ctx, restoreDestination)
		if serr != nil {
			serr = fmt.Errorf("the backup destination saved in the panel cannot be read: %w", serr)
			// Nothing was downloaded, so a few tries cost nothing.
			if len(job.Errors)+1 < DiskJobMaxAttempts {
				return serr
			}
			vmRepo.UpdateStatus(ctx, vm.ID, models.VMStatusError)
			return river.JobCancel(serr)
		}
		req.ObjectStore = store
	}

	// Attach the node's auth token + id; the agent's auth interceptor requires a
	// Bearer token over TLS, otherwise the call is rejected as Unauthenticated.
	resp, err := client.ExecuteVMCommand(agentAuthContext(cmdCtx, node), req)

	// Idempotent delete: if the domain is already gone on the node, that IS the
	// desired end state of a delete — treat it as success and proceed to release
	// the IP/network and remove the DB row, so orphaned records can be cleaned up
	// instead of failing forever with "domain not found".
	if job.Args.Operation == VMOpDelete {
		reason := ""
		if err != nil {
			reason = err.Error()
		} else if resp != nil && !resp.Success {
			reason = resp.Error.GetMessage() + " " + resp.GetMessage()
		}
		if reason != "" && isDomainNotFound(reason) {
			w.logger.WarnContext(ctx, "delete: domain already gone, cleaning up records", "vm_id", vm.ID)
			err = nil
			resp = &pb.VMCommandResponse{Success: true}
		}
	}

	if err != nil {
		w.logger.ErrorContext(ctx, "failed to execute VM command",
			"error", err,
			"vm_id", vm.ID,
			"command", command,
		)

		// Check if error is retryable
		retry := IsRetryableError(err)
		if restoresBackup(vmConfig) {
			// Each new try may download the disk again, so only a failure
			// that can clear, and only a few times.
			retry = !permanentDiskFailure(err, nil) && len(job.Errors)+1 < DiskJobMaxAttempts
		}
		if retry {
			if w.metrics != nil {
				w.metrics.RecordJobRetried()
			}
			return fmt.Errorf("retryable error executing VM command: %w", err)
		}

		// Update VM status to error
		if !keepsStateOnFailure(job.Args.Operation) {
			vmRepo.UpdateStatus(ctx, vm.ID, models.VMStatusError)
		}
		failVMOperation(ctx, opDB, deleteOpID, err.Error())

		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return river.JobCancel(fmt.Errorf("non-retryable error executing VM command: %w", err))
	}

	if !resp.Success {
		// The agent reports the reason in either the structured Error or the
		// top-level Message; prefer whichever is populated so the real cause
		// surfaces instead of an empty "VM command failed:".
		detail := resp.Error.GetMessage()
		if detail == "" {
			detail = resp.GetMessage()
		}
		if detail == "" {
			detail = "agent reported failure without a message"
		}
		permanent := permanentVMFailure(resp.Error, detail)
		// An agent from before templates carried a kind takes the reference for
		// a file path and cannot find it. Say what is actually wrong.
		if kind, _ := models.SplitGuestImageRef(vmConfig.GetImageId()); kind != models.OSTypeLinux &&
			strings.Contains(detail, "template image not found at guest:") {
			detail = fmt.Sprintf("the agent on node %s is older than the panel and cannot install %s systems; update it under Settings, System and try again", node.Name, kind)
		}
		// An agent from before installs from ISOs, or images uploaded to the
		// panel, takes those references for file paths too.
		if strings.Contains(detail, "template image not found at "+models.BlankImageRef) {
			detail = fmt.Sprintf("the agent on node %s is older than the panel and cannot install a VM from an ISO; update it under Nodes and try again", node.Name)
		} else if strings.Contains(detail, "template image not found at upload:") {
			detail = fmt.Sprintf("the agent on node %s is older than the panel and cannot use images uploaded to the panel; update it under Nodes and try again", node.Name)
		}
		// Likewise an agent from before customer URLs were fetched under their
		// own rules: it does not fetch one at all, which is the point.
		if _, customer := models.SplitCustomerISORef(vmConfig.GetImageId()); customer &&
			strings.Contains(detail, "template image not found at "+models.CustomerISORef("")) {
			detail = "this server's node cannot fetch an ISO from a URL until its agent is updated; ask support to update it"
		}
		// An earlier try of this restore is still downloading on the node (the
		// panel restarted, or lost the connection). It has not failed: ask again
		// later, without using up a try, and finish the VM when it is done.
		if restoresBackup(vmConfig) && createStillRunning(detail) && time.Since(job.CreatedAt) < 2*diskTransferTimeout {
			w.logger.InfoContext(ctx, "the node is still restoring this VM's disk; asking again later", "vm_id", vm.ID)
			return river.JobSnooze(2 * time.Minute)
		}
		// A start, stop or restart the node did not carry out leaves the VM
		// where the node says it is: a guest still shutting down is running,
		// not broken. One that found the VM as asked already is done.
		nodeSays, asked := powerOutcome(job.Args.Operation, resp.GetState())
		if nodeSays != "" {
			if err := vmRepo.UpdateStatus(ctx, vm.ID, nodeSays); err != nil {
				w.logger.ErrorContext(ctx, "failed to update VM status", "error", err, "vm_id", vm.ID)
			}
			if asked {
				return nil
			}
		}
		w.logger.ErrorContext(ctx, "VM command failed",
			"vm_id", vm.ID,
			"error_code", resp.Error.GetCode(),
			"error_message", detail,
		)

		// A disc that did not go in or come out leaves the VM as it was.
		if nodeSays == "" && !keepsStateOnFailure(job.Args.Operation) {
			vmRepo.UpdateStatus(ctx, vm.ID, models.VMStatusError)
		}
		failVMOperation(ctx, opDB, deleteOpID, detail)

		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		// The node has already retried the transfer itself, and a refusal does
		// not change: trying again only downloads the file again.
		if permanent || job.Args.Operation == VMOpAttachISO || restoresBackup(vmConfig) {
			return river.JobCancel(fmt.Errorf("VM command failed: %s", detail))
		}
		return fmt.Errorf("VM command failed: %s", detail)
	}

	// Update VM status based on operation
	var newStatus models.VMStatus
	switch job.Args.Operation {
	case VMOpCreate:
		// The agent boots the VM as part of create (and announces its IP via
		// gratuitous ARP), so a freshly provisioned VM comes up running — as
		// commercial VM panels do — instead of sitting 'stopped'. If the agent's
		// start actually failed, the periodic status reconciler corrects this to
		// 'stopped' within a minute.
		newStatus = models.VMStatusRunning

		// The domain now exists on the node, so push the VM's stored network
		// state (IP, bandwidth, the default firewall seed) to the host.
		// Best-effort: a failure here leaves the VM as open as it was before
		// this feature, and any later firewall mutation re-applies full state.
		w.applyPostCreateNetworkConfig(ctx, client, node, vm)
		w.confirmLimits(ctx, client, node, vm, opDB)
		recordRestoredDisks(ctx, opDB, vm.ID, resp.GetRestoredDisks(), w.logger)
	case VMOpStart:
		newStatus = models.VMStatusRunning
	case VMOpStop:
		// An agent from before stops waited for the guest answers at once, so
		// the VM is stopped when its node's own status says it is off.
		if command == pb.VMCommandType_VM_COMMAND_TYPE_STOP {
			if err := waitStopped(cmdCtx, client, node, vm.ID, shutOffWait); err != nil {
				return fmt.Errorf("the guest was asked to shut down and is not off yet: %w", err)
			}
		}
		newStatus = models.VMStatusStopped
	case VMOpRestart:
		newStatus = models.VMStatusRunning
	case VMOpDelete:
		// The agent confirmed the domain is destroyed. Now (and only now) it is
		// safe to release the VM's IP/network allocation and remove its DB row.
		// Doing this before agent confirmation risked handing a still-live IP to
		// the next VM. On cleanup failure we return an error so the job retries
		// rather than leaving the IP leaked and the row orphaned.
		// Tear the VM's floating IPs off the host BEFORE releasing addresses. A
		// floating IP survives its VM by design, but its DNAT still points at the
		// VM's own address — which cleanupDeletedVM is about to return to the
		// pool. Left in place, the next VM to be handed that address silently
		// receives traffic destined for someone else's floating IP.
		w.detachFloatingIPsOnNode(ctx, client, node, vm.ID)

		stepVMOperation(ctx, opDB, deleteOpID, 2, "Releasing IP & network")
		keptNote := recordKeptVolumes(ctx, opDB, vm, node.ID, resp.GetKeptVolumes(), w.logger)
		if err := w.cleanupDeletedVM(ctx, vm.ID); err != nil {
			w.logger.ErrorContext(ctx, "failed to clean up deleted VM records",
				"vm_id", vm.ID, "error", err)
			failVMOperation(ctx, opDB, deleteOpID, err.Error())
			if w.metrics != nil {
				w.metrics.RecordJobFailed()
			}
			return fmt.Errorf("failed to clean up deleted VM records: %w", err)
		}
		completeVMOperation(ctx, opDB, deleteOpID, "VM deleted"+keptNote)
		newStatus = ""
	case VMOpSuspend:
		newStatus = models.VMStatusSuspended
	case VMOpUnsuspend:
		newStatus = models.VMStatusRunning
	case VMOpRebuild:
		// A reinstall ends like a create: the VM is started on its fresh disk
		// and the host is given its network state again (the firewall may have
		// gained a rule for the new system's way in). A VM that does not start
		// is left stopped and says so in the log; the reinstall itself is done.
		startCtx, cancelStart := context.WithTimeout(ctx, 2*time.Minute)
		sresp, serr := client.ExecuteVMCommand(agentAuthContext(startCtx, node), &pb.VMCommandRequest{
			VmId: vm.ID, Command: pb.VMCommandType_VM_COMMAND_TYPE_START,
		})
		cancelStart()
		if serr != nil || !sresp.GetSuccess() {
			newStatus = models.VMStatusStopped
			w.logger.ErrorContext(ctx, "reinstall done but the VM did not start",
				"vm_id", vm.ID, "error", serr, "detail", sresp.GetMessage())
		} else {
			newStatus = models.VMStatusRunning
			w.applyPostCreateNetworkConfig(ctx, client, node, vm)
		}
		dropSnapshotRecords(ctx, vm.ID, w.logger)
		resetBackupChain(ctx, vm.ID)
	case VMOpResize:
		// A billing package change stops a running VM to resize it; boot it
		// again here, after the resize, so the start cannot overtake it.
		var p struct {
			StartAfter bool `json:"start_after"`
		}
		_ = json.Unmarshal(job.Args.Params, &p)
		if p.StartAfter {
			// The stop was a guest shutdown request, which may not have
			// finished. The new CPU and memory apply only from a cold boot, so
			// wait for the guest to power off (90s), cut power if it has not,
			// then boot.
			_ = waitStopped(cmdCtx, client, node, vm.ID, 90*time.Second)
			_, _ = client.ExecuteVMCommand(agentAuthContext(cmdCtx, node), &pb.VMCommandRequest{
				VmId: vm.ID, Command: pb.VMCommandType_VM_COMMAND_TYPE_FORCE_STOP,
			})
			sresp, serr := client.ExecuteVMCommand(agentAuthContext(cmdCtx, node), &pb.VMCommandRequest{
				VmId: vm.ID, Command: pb.VMCommandType_VM_COMMAND_TYPE_START,
			})
			if serr != nil || !sresp.GetSuccess() {
				w.logger.ErrorContext(ctx, "resize done but the VM did not start again",
					"vm_id", vm.ID, "error", serr, "detail", sresp.GetMessage())
			} else {
				newStatus = models.VMStatusRunning
			}
		}
	}

	// Record what the agent just confirmed about the VM's ISO drive, so the
	// panel can say whether there is anything to unmount. Written here, after
	// the command succeeded, rather than when the job was queued: a failed
	// detach must not make the panel claim the drive is empty.
	if opDB != nil {
		var p struct {
			ImagePath string            `json:"image_path"`
			Metadata  map[string]string `json:"metadata"`
		}
		_ = json.Unmarshal(job.Args.Params, &p)
		// The second drive has its own column; the first keeps the old one.
		column := "attached_iso"
		if p.Metadata[models.ISOSlotKey] == strconv.Itoa(models.ISOSlotDrivers) {
			column = "attached_iso_2"
		}
		var iso *string
		switch job.Args.Operation {
		case VMOpAttachISO:
			iso = &p.ImagePath
		case VMOpCreate:
			installed := p.Metadata[models.InstallISOKey]
			iso = &installed
			if drivers := p.Metadata[models.DriversISOKey]; drivers != "" {
				if err := opDB.WithContext(ctx).Table("vms").Where("id = ?", vm.ID).Update("attached_iso_2", drivers).Error; err != nil {
					w.logger.ErrorContext(ctx, "failed to record attached ISO", "error", err, "vm_id", vm.ID)
				}
			}
		case VMOpDetachISO:
			empty := ""
			iso = &empty
		}
		if iso != nil {
			// Table() rather than Model(): the field is read-only on the model
			// (see models.VM.AttachedISO), so a model update would skip it.
			if err := opDB.WithContext(ctx).Table("vms").Where("id = ?", vm.ID).Update(column, *iso).Error; err != nil {
				w.logger.ErrorContext(ctx, "failed to record attached ISO", "error", err, "vm_id", vm.ID)
			}
		}
	}

	// Rescue mode is recorded once the node has done it, so the panel never
	// says a VM is in rescue that would boot its own disk.
	if op := job.Args.Operation; opDB != nil && (op == VMOpRescue || op == VMOpUnrescue) {
		mode, kind := op == VMOpRescue, ""
		if mode {
			kind = models.RescueKindImage
		}
		if err := opDB.WithContext(ctx).Table("vms").Where("id = ?", vm.ID).
			Updates(map[string]any{"rescue_mode": mode, "rescue_kind": kind}).Error; err != nil {
			w.logger.ErrorContext(ctx, "failed to record rescue mode", "error", err, "vm_id", vm.ID)
		}
	}

	if newStatus != "" {
		if err := vmRepo.UpdateStatus(ctx, vm.ID, newStatus); err != nil {
			w.logger.ErrorContext(ctx, "failed to update VM status",
				"error", err,
				"vm_id", vm.ID,
			)
		}
	}

	// A new or reinstalled VM is up: let whoever is listening tell its owner.
	// Detached from the job, so a slow mail server cannot hold the queue or
	// fail the operation.
	if op := job.Args.Operation; (op == VMOpCreate || op == VMOpRebuild) && VMDoneHook != nil {
		go VMDoneHook(context.WithoutCancel(ctx), vm.ID, op)
	}

	latency := time.Since(startTime)
	if w.metrics != nil {
		w.metrics.RecordJobProcessed("vm_operation", latency)
	}

	w.logger.InfoContext(ctx, "VM operation completed successfully",
		"job_id", jobID,
		"vm_id", vm.ID,
		"operation", job.Args.Operation,
		"latency_ms", latency.Milliseconds(),
	)

	return nil
}

// confirmLimits asks the node to apply a new VM's limits once more and records
// the outcome on the VM. A current agent already defined the VM with them; an
// older one ignored them, and this is where that shows.
func (w *VMOperationWorker) confirmLimits(ctx context.Context, client pb.NodeAgentClient, node *models.Node, vm *models.VM, db *gorm.DB) {
	limits := vm.Limits.WithThrottle(vm.Throttle)
	if limits.IsZero() || db == nil {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	resp, err := client.SetVMLimits(agentAuthContext(callCtx, node), &pb.SetVMLimitsRequest{VmId: vm.ID, Limits: LimitsProto(limits)})
	cancel()
	note := LimitsNote(node.Name, resp, err)
	if note != nil {
		w.logger.WarnContext(ctx, "new VM's limits not applied", "vm_id", vm.ID, "note", *note)
	}
	if err := db.WithContext(ctx).Table("vms").Where("id = ?", vm.ID).Update("limits_note", note).Error; err != nil {
		w.logger.ErrorContext(ctx, "failed to record the VM's limits note", "vm_id", vm.ID, "error", err)
	}
}

// applyPostCreateNetworkConfig enforces a freshly created VM's stored network
// state (IP, bandwidth, VLAN, anti-spoofing, firewall rules) on the node right
// after the create succeeded — without it the default firewall seeded by the
// panel would sit in the DB unenforced until the first firewall mutation.
// Best-effort: errors are logged, never failing the create.
func (w *VMOperationWorker) applyPostCreateNetworkConfig(ctx context.Context, client pb.NodeAgentClient, node *models.Node, vm *models.VM) {
	if globalWorkerContext == nil || globalWorkerContext.NetworkRepo == nil {
		return
	}
	network, err := globalWorkerContext.NetworkRepo.GetByVMID(ctx, vm.ID)
	if err != nil || network.IPAddress == "" {
		// No interface → nothing enforceable; rules apply on IP assignment.
		return
	}
	rules, err := repository.NewFirewallRepository(globalWorkerContext.DB).ListEffectiveByVMID(ctx, vm.ID)
	if err != nil {
		w.logger.WarnContext(ctx, "post-create: failed to load firewall rules", "vm_id", vm.ID, "error", err)
		return
	}
	// A NAT VM's port forwards exist from the start, and are read by the apply.
	var forwards int64
	_ = globalWorkerContext.DB.WithContext(ctx).Model(&models.PortForward{}).Where("vm_id = ?", vm.ID).Count(&forwards).Error
	paramMap := map[string]interface{}{
		"ip_address":      network.IPAddress,
		"bandwidth_limit": network.BandwidthLimit,
		"vlan_id":         network.VLANID,
		"anti_spoofing":   network.AntiSpoofing,
		"firewall_rules":  rules,
	}
	// Every address the VM holds goes with it, each pinned to its pool's
	// bridge: a reinstalled VM keeps its further addresses and cards on the host.
	facts := vmAddressFacts(ctx, globalWorkerContext.DB, vm.ID)
	served := false
	for _, f := range facts {
		served = served || f.DHCP
	}
	if all, err := globalWorkerContext.NetworkRepo.ListByVMID(ctx, vm.ID); err == nil {
		var extra []string
		bridges, prefixes := map[string]string{}, map[string]int{}
		antiSpoof := network.AntiSpoofing
		for _, n := range all {
			antiSpoof = antiSpoof || n.AntiSpoofing
			if n.IPAddress != "" && n.IPAddress != network.IPAddress {
				extra = append(extra, n.IPAddress)
			}
		}
		for ip, f := range facts {
			if f.Bridge != "" {
				bridges[ip] = f.Bridge
			}
			if f.Prefix > 0 {
				prefixes[ip] = f.Prefix
			}
		}
		paramMap["anti_spoofing"], paramMap["extra_ips"] = antiSpoof, extra
		paramMap["ip_bridges"], paramMap["ip_prefixes"] = bridges, prefixes
		served = served || len(extra) > 0
	}
	// A reinstalled VM with further cards has only its first one set up by the
	// new disk; the guest is given the rest the way an address change does.
	if gw, prefix, ok := vmPrimaryPool(ctx, globalWorkerContext.DB, vm.ID, network.IPAddress); ok && vmCardCount(ctx, globalWorkerContext.DB, vm.ID) > 1 {
		paramMap["configure_guest"], paramMap["gateway"], paramMap["netmask"] = true, gw, prefix
		served = true
	}
	// The routed IPv6 prefix is host state too (neighbour + route + ip6tables),
	// so it ships with the same post-create apply.
	var v6 models.VMIPv6Prefix
	if err := globalWorkerContext.DB.WithContext(ctx).Where("vm_id = ?", vm.ID).First(&v6).Error; err == nil {
		paramMap["ipv6_prefix"] = v6.Prefix
		paramMap["ipv6_address"] = v6.Address()
		paramMap["ipv6_gateway"] = models.IPv6LinkLocalGateway
	} else if len(rules) == 0 && !vm.SMTPBlocked && forwards == 0 && !served {
		// Nothing to enforce, and an empty ReplaceAll would still be a no-op
		// firewall-wise — skip the round-trip.
		return
	}
	params, err := json.Marshal(paramMap)
	if err != nil {
		return
	}

	job := &river.Job[VMOperationJob]{Args: VMOperationJob{
		VMID:      vm.ID,
		NodeID:    vm.NodeID,
		Operation: VMOpConfigureNetwork,
		Params:    params,
	}}
	if err := w.handleConfigureNetwork(ctx, client, node, vm, job); err != nil {
		w.logger.WarnContext(ctx, "post-create network config failed; default firewall not yet enforced (re-applied on next firewall change)",
			"vm_id", vm.ID, "error", err)
	}
}

// cleanupDeletedVM releases a destroyed VM's IP/network allocation and removes
// its database row. It runs in a single transaction so the resources are freed
// atomically after the agent confirms the hypervisor domain is gone.
func (w *VMOperationWorker) cleanupDeletedVM(ctx context.Context, vmID string) error {
	if globalWorkerContext == nil {
		return fmt.Errorf("worker context not initialized")
	}
	db := globalWorkerContext.DB
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if ipam := globalWorkerContext.IPAMRepo; ipam != nil {
			if err := ipam.WithDB(tx).ReleaseAddressesByVMID(ctx, vmID); err != nil {
				return fmt.Errorf("release IPs: %w", err)
			}
			if err := ipam.WithDB(tx).ReleaseIPv6PrefixesByVMID(ctx, vmID); err != nil {
				return fmt.Errorf("release IPv6 prefix: %w", err)
			}
		}
		if net := globalWorkerContext.NetworkRepo; net != nil {
			if err := net.WithDB(tx).DeleteByVMID(ctx, vmID); err != nil {
				return fmt.Errorf("delete network rows: %w", err)
			}
		}
		// The VM's cards go with it, so their MACs can be used again.
		if tx.Migrator().HasTable(&models.VMNIC{}) {
			if err := tx.Where("vm_id = ?", vmID).Delete(&models.VMNIC{}).Error; err != nil {
				return fmt.Errorf("delete network cards: %w", err)
			}
		}
		// Release pending disk-quota reservations for this VM so a confirmed worker
		// deletion also clears orphan capacity that would otherwise over-count.
		if res := repository.NewDiskQuotaReservationRepository(db); res != nil {
			if err := res.WithDB(tx).DeleteByVMIDTx(ctx, tx, vmID); err != nil {
				return fmt.Errorf("release disk reservations: %w", err)
			}
		}
		if err := globalWorkerContext.VMRepo.WithDB(tx).Delete(ctx, vmID); err != nil {
			return fmt.Errorf("delete VM row: %w", err)
		}
		return nil
	})
}

// Timeout overrides River's 1-minute default for address changes. Rewriting
// the guest can take a guest-agent wait or a disk edit; a shorter deadline
// made River retry while the agent was still working, and the two calls
// fought over the VM.
func (w *VMOperationWorker) Timeout(job *river.Job[VMOperationJob]) time.Duration {
	// Every operation gets slightly more than the deadline its agent call
	// runs under (an hour for create, five minutes otherwise). River's own
	// default is one minute, which cancelled the panel side of a long create
	// or rebuild while the agent carried on.
	if job.Args.Operation == VMOpCreate {
		if createRestoresBackup(job.Args) {
			return diskTransferTimeout + 5*time.Minute
		}
		return 65 * time.Minute
	}
	if job.Args.Operation == VMOpRescue || job.Args.Operation == VMOpResetPassword {
		return 35 * time.Minute
	}
	return 6 * time.Minute
}

// verifiedHostnames are the hostnames the node routes to the VM.
func verifiedHostnames(ctx context.Context, db *gorm.DB, vmID string) ([]*pb.HostnameForward, error) {
	var rows []models.VMHostname
	if !db.Migrator().HasTable(&models.VMHostname{}) {
		return nil, nil // a test schema without NAT VMs
	}
	if err := db.WithContext(ctx).Where("vm_id = ? AND verified_at IS NOT NULL", vmID).Order("hostname").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*pb.HostnameForward, 0, len(rows))
	for _, h := range rows {
		out = append(out, &pb.HostnameForward{Hostname: h.Hostname, HttpPort: int32(h.HTTPPort), HttpsPort: int32(h.HTTPSPort)})
	}
	return out, nil
}

// netConfigLocks serialises network applies per VM; netConfigDone holds the
// highest job ID applied per VM.
var netConfigLocks, netConfigDone sync.Map

// handleConfigureNetwork dispatches a ConfigureNetwork operation to the agent
// via the ApplyNetworkConfig gRPC method.
func (w *VMOperationWorker) handleConfigureNetwork(ctx context.Context, client pb.NodeAgentClient, node *models.Node, vm *models.VM, job *river.Job[VMOperationJob]) error {
	var params struct {
		IPAddress       string                `json:"ip_address"`
		BandwidthLimit  int64                 `json:"bandwidth_limit"`
		VLANID          *int                  `json:"vlan_id,omitempty"`
		AntiSpoofing    bool                  `json:"anti_spoofing"`
		Gateway         string                `json:"gateway"`
		Netmask         int                   `json:"netmask"`
		ConfigureGuest  bool                  `json:"configure_guest"`
		ExtraIPs        []string              `json:"extra_ips"`
		IPBridges       map[string]string     `json:"ip_bridges"`
		IPv6Prefix      string                `json:"ipv6_prefix"`
		IPv6Address     string                `json:"ipv6_address"`
		IPv6Gateway     string                `json:"ipv6_gateway"`
		FirewallDefault string                `json:"firewall_default"`
		BlockSMTP       bool                  `json:"block_smtp"`
		IPPrefixes      map[string]int        `json:"ip_prefixes"`
		FirewallRules   []models.FirewallRule `json:"firewall_rules,omitempty"`
		PortForwards    []struct {
			ExternalPort int    `json:"external_port"`
			InternalPort int    `json:"internal_port"`
			Protocol     string `json:"protocol"`
			SourceIP     string `json:"source_ip"`
		} `json:"port_forwards,omitempty"`
	}

	if err := json.Unmarshal(job.Args.Params, &params); err != nil {
		return fmt.Errorf("failed to parse network config params: %w", err)
	}

	// One apply per VM at a time, and a job that a newer one has already
	// overtaken is dropped: the agent replaces the whole config, so applying
	// an older snapshot last would undo the newer change. A guest
	// reconfiguration is never dropped; nothing later repeats it.
	// ponytail: in-process lock, use a Postgres advisory lock if the panel
	// ever runs more than one worker process.
	lock, _ := netConfigLocks.LoadOrStore(vm.ID, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	// The post-create step calls this with a job built by hand, which has no
	// row behind it (and so no ID): it is never skipped and never recorded.
	var jobID int64
	if job.JobRow != nil {
		jobID = job.ID
	}
	if last, ok := netConfigDone.Load(vm.ID); ok && jobID != 0 && last.(int64) > jobID && !params.ConfigureGuest {
		return nil
	}

	// Rules, policy and port forwards are read now, not taken from the job:
	// the copy in the job is as old as the enqueue. The copy is the fallback.
	rules := params.FirewallRules
	var hostnames []*pb.HostnameForward
	var freshPFs []models.PortForward
	havePFs := false
	if globalWorkerContext != nil && globalWorkerContext.DB != nil {
		db := globalWorkerContext.DB.WithContext(ctx)
		fresh, err := repository.NewFirewallRepository(globalWorkerContext.DB).ListEffectiveByVMID(ctx, vm.ID)
		if err != nil {
			// The job's copy may predate a group change; sending it would undo it.
			return fmt.Errorf("failed to load the VM's firewall rules: %w", err)
		}
		rules = fresh
		var policy struct {
			FirewallDefault string
			SMTPBlocked     bool `gorm:"column:smtp_blocked"`
		}
		if db.Table("vms").Select("firewall_default, smtp_blocked").Where("id = ?", vm.ID).Scan(&policy).Error == nil {
			params.FirewallDefault, params.BlockSMTP = policy.FirewallDefault, policy.SMTPBlocked
		}
		havePFs = db.Where("vm_id = ?", vm.ID).Find(&freshPFs).Error == nil
		if hosts, err := verifiedHostnames(ctx, db, vm.ID); err != nil {
			return fmt.Errorf("failed to load the VM's hostnames: %w", err)
		} else {
			hostnames = hosts
		}
	}
	fwRules := make([]*pb.FirewallRule, 0, len(rules))
	for _, r := range rules {
		fwRules = append(fwRules, firewallRuleToProto(r))
	}

	// Build network interface with anti-spoofing flag + VLAN tag.
	var vlanID int32
	if params.VLANID != nil {
		vlanID = int32(*params.VLANID)
	}
	netmask := params.Netmask
	if netmask == 0 {
		netmask = params.IPPrefixes[params.IPAddress]
	}
	// Resolvers, DHCP and further IPv6 addresses are read now, like the rules.
	facts := map[string]addressFacts{}
	var v6dns, v6extra []string
	if db := workerDB(); db != nil {
		facts = vmAddressFacts(ctx, db, vm.ID)
		v6dns, v6extra = vmIPv6Facts(ctx, db, vm.ID)
	}
	if len(v6dns) == 0 {
		v6dns = ipv6DNSFor(params.IPv6Prefix)
	}
	iface := &pb.NetworkInterface{
		Name:         "eth0",
		Type:         pb.NetworkInterfaceType_NETWORK_INTERFACE_TYPE_BRIDGE,
		IpAddress:    params.IPAddress,
		AntiSpoofing: params.AntiSpoofing,
		VlanId:       vlanID,
		Netmask:      int32(netmask),
		Gateway:      params.Gateway,
		BridgeName:   params.IPBridges[params.IPAddress],
		Ipv6Prefix:   params.IPv6Prefix,
		Ipv6Address:  params.IPv6Address,
		Ipv6Gateway:  params.IPv6Gateway,
		Ipv6Dns:      v6dns,
		Dns:          facts[hostIP(params.IPAddress)].DNS,
		DhcpServer:   facts[hostIP(params.IPAddress)].DHCP,
		Mtu:          int32(facts[hostIP(params.IPAddress)].MTU),
	}
	if params.IPv6Prefix != "" {
		iface.Ipv6Extra = v6extra
	}
	if iface.DhcpServer && iface.Gateway == "" {
		iface.Gateway = facts[hostIP(params.IPAddress)].Gateway // the lease's router
	}
	interfaces := []*pb.NetworkInterface{iface}
	for i, ip := range params.ExtraIPs {
		interfaces = append(interfaces, &pb.NetworkInterface{
			Name:       fmt.Sprintf("eth0:%d", i+1),
			Type:       pb.NetworkInterfaceType_NETWORK_INTERFACE_TYPE_BRIDGE,
			IpAddress:  ip,
			BridgeName: params.IPBridges[ip],
			Netmask:    int32(params.IPPrefixes[ip]),
			DhcpServer: facts[hostIP(ip)].DHCP,
			Mtu:        int32(facts[hostIP(ip)].MTU),
		})
	}

	var pfRules []*pb.PortForward
	if havePFs {
		for _, pf := range freshPFs {
			pfRules = append(pfRules, &pb.PortForward{
				ExternalPort: int32(pf.ExternalPort),
				InternalPort: int32(pf.InternalPort),
				Protocol:     pf.Protocol,
				SourceCidr:   pf.SourceIP,
			})
		}
	} else {
		for _, pf := range params.PortForwards {
			pfRules = append(pfRules, &pb.PortForward{
				ExternalPort: int32(pf.ExternalPort),
				InternalPort: int32(pf.InternalPort),
				Protocol:     pf.Protocol,
				SourceCidr:   pf.SourceIP,
			})
		}
	}

	req := &pb.NetworkConfigRequest{
		VmId: vm.ID,
		Config: &pb.VMNetworkConfig{
			Interfaces:    interfaces,
			FirewallRules: fwRules,
			PortForwards:  pfRules,
			BandwidthLimits: &pb.BandwidthLimit{
				IngressRateMbps: int32(params.BandwidthLimit),
				EgressRateMbps:  int32(params.BandwidthLimit),
			},
			FirewallDefault:  params.FirewallDefault,
			BlockSmtp:        params.BlockSMTP,
			HostnameForwards: hostnames,
		},
		ReplaceAll:     true,
		ConfigureGuest: params.ConfigureGuest && params.IPAddress != "",
	}

	resp, err := client.ApplyNetworkConfig(agentAuthContext(ctx, node), req)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to apply network config",
			"error", err,
			"vm_id", vm.ID,
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return fmt.Errorf("failed to apply network config: %w", err)
	}

	if !resp.Success {
		errMsg := "agent reported failure"
		if resp.Error != nil {
			errMsg = resp.Error.Message
		}
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return fmt.Errorf("network config failed: %s", errMsg)
	}

	if last, ok := netConfigDone.Load(vm.ID); jobID != 0 && (!ok || last.(int64) < jobID) {
		netConfigDone.Store(vm.ID, jobID)
	}

	// Whether the node routes the VM's hostnames is said beside each of them.
	if len(hostnames) > 0 && globalWorkerContext != nil && globalWorkerContext.DB != nil {
		if err := globalWorkerContext.DB.WithContext(ctx).Model(&models.VMHostname{}).
			Where("vm_id = ? AND verified_at IS NOT NULL", vm.ID).Update("node_error", resp.GetHostnameError()).Error; err != nil {
			w.logger.WarnContext(ctx, "could not record whether the node routes the VM's hostnames", "vm_id", vm.ID, "error", err)
		}
	}

	// What the guest did not take is said on the VM's page; a later change it
	// did take clears it.
	if req.ConfigureGuest && globalWorkerContext != nil && globalWorkerContext.DB != nil {
		var note interface{}
		if resp.GetGuestPending() != "" {
			note = resp.GetGuestPending()
		}
		if err := globalWorkerContext.DB.WithContext(ctx).Table("vms").Where("id = ?", vm.ID).
			Updates(map[string]interface{}{"guest_network_note": note, "guest_network_pending": resp.GetGuestRetry()}).Error; err != nil {
			w.logger.WarnContext(ctx, "could not record the guest's address state", "vm_id", vm.ID, "error", err)
		}
	}

	w.logger.InfoContext(ctx, "network config applied successfully",
		"vm_id", vm.ID,
		"anti_spoofing", params.AntiSpoofing,
	)

	if w.metrics != nil {
		w.metrics.RecordJobProcessed("configure_network", time.Since(time.Now()))
	}

	return nil
}

// ipv6DNSFor returns the resolvers a guest with a delegated prefix gets; nil
// when there is no prefix, so v4-only messages stay exactly as before.
func ipv6DNSFor(prefix string) []string {
	if prefix == "" {
		return nil
	}
	return models.DefaultIPv6DNS
}

// modelDirectionToProto converts model direction string to proto enum
func modelDirectionToProto(d string) pb.FirewallDirection {
	switch d {
	case "inbound":
		return pb.FirewallDirection_FIREWALL_DIRECTION_INBOUND
	case "outbound":
		return pb.FirewallDirection_FIREWALL_DIRECTION_OUTBOUND
	default:
		return pb.FirewallDirection_FIREWALL_DIRECTION_INBOUND
	}
}

// firewallRuleToProto converts a stored rule for the agent. A reject travels
// as DENY plus the reject flag, so an agent that predates reject drops the
// traffic instead of refusing the whole rule set.
func firewallRuleToProto(r models.FirewallRule) *pb.FirewallRule {
	action := modelActionToProto(r.Action)
	reject := r.Action == "reject"
	if reject {
		action = pb.FirewallAction_FIREWALL_ACTION_DENY
	}
	return &pb.FirewallRule{
		Direction:  modelDirectionToProto(r.Direction),
		Action:     action,
		Protocol:   r.Protocol,
		SourceCidr: r.SourceIP,
		DestPort:   r.PortRange,
		Priority:   int32(r.Priority),
		Reject:     reject,
		IcmpType:   r.ICMPType,
		Log:        r.Log,
		Family:     r.Family,
	}
}

// modelActionToProto converts model action string to proto enum
func modelActionToProto(a string) pb.FirewallAction {
	switch a {
	case "allow":
		return pb.FirewallAction_FIREWALL_ACTION_ALLOW
	case "deny":
		return pb.FirewallAction_FIREWALL_ACTION_DENY
	case "reject":
		return pb.FirewallAction_FIREWALL_ACTION_REJECT
	default:
		return pb.FirewallAction_FIREWALL_ACTION_DENY
	}
}

// powerOutcome is, for a start, stop or restart the node did not carry out, the
// status the node reports the VM in ("" when it did not say, or for another
// operation), and whether that is what was asked.
func powerOutcome(op VMOperationType, state pb.VMState) (models.VMStatus, bool) {
	var got models.VMStatus
	switch state {
	case pb.VMState_VM_STATE_RUNNING:
		got = models.VMStatusRunning
	case pb.VMState_VM_STATE_STOPPED:
		got = models.VMStatusStopped
	default:
		return "", false
	}
	switch op {
	case VMOpStart:
		return got, got == models.VMStatusRunning
	case VMOpStop:
		return got, got == models.VMStatusStopped
	case VMOpRestart:
		return got, false
	}
	return "", false
}

// isoOperation reports a job that only changes a VM's CD drives.
func isoOperation(op VMOperationType) bool { return op == VMOpAttachISO || op == VMOpDetachISO }

// keepsStateOnFailure reports a job whose failure leaves the VM as it was: a
// disc, a password or rescue mode that did not change is no fault of the VM.
func keepsStateOnFailure(op VMOperationType) bool {
	return isoOperation(op) || op == VMOpResetPassword || op == VMOpRescue || op == VMOpUnrescue
}

// TemplateSyncWorker handles OS template synchronization
// Queue: default (50 workers)
type TemplateSyncWorker struct {
	river.WorkerDefaults[TemplateSyncJob]
	logger       *slog.Logger
	templateRepo *repository.TemplateRepository
	nodeRepo     *repository.NodeRepository
	db           *gorm.DB
	jobManager   *JobManager
	metrics      *MetricsCollector
}

// NewTemplateSyncWorker creates a new template sync worker
func NewTemplateSyncWorker(logger *slog.Logger, templateRepo *repository.TemplateRepository, nodeRepo *repository.NodeRepository, db *gorm.DB) *TemplateSyncWorker {
	w := &TemplateSyncWorker{
		logger:       logger,
		templateRepo: templateRepo,
		nodeRepo:     nodeRepo,
		db:           db,
	}

	if globalWorkerContext != nil {
		w.jobManager = NewJobManager(globalWorkerContext.DB)
		w.metrics = globalWorkerContext.Metrics
	}

	return w
}

// Timeout lets a node fetch a large image (a Windows ISO, a refreshed cloud
// image) or take one uploaded to the panel; River's default is a minute.
func (w *TemplateSyncWorker) Timeout(*river.Job[TemplateSyncJob]) time.Duration { return 3 * time.Hour }

// Work implements the template sync job handler
func (w *TemplateSyncWorker) Work(ctx context.Context, job *river.Job[TemplateSyncJob]) error {
	startTime := time.Now()
	jobID := fmt.Sprintf("%d", job.ID)

	w.logger.InfoContext(ctx, "processing template sync",
		"job_id", jobID,
		"template_id", job.Args.TemplateID,
		"nodes_count", len(job.Args.NodeIDs),
		"force", job.Args.Force,
		"attempt", job.Attempt,
	)

	template, err := w.templateRepo.GetByID(ctx, job.Args.TemplateID)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to fetch template",
			"error", err,
			"template_id", job.Args.TemplateID,
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return fmt.Errorf("failed to fetch template: %w", err)
	}

	successCount := 0
	var syncErrors []error

	for _, nodeID := range job.Args.NodeIDs {
		if err := w.syncTemplateToNode(ctx, template, nodeID, job.Args.Force, jobID); err != nil {
			w.logger.ErrorContext(ctx, "failed to sync template to node",
				"error", err,
				"template_id", job.Args.TemplateID,
				"node_id", nodeID,
			)
			syncErrors = append(syncErrors, err)
		} else {
			successCount++
		}
	}

	// Record metrics
	latency := time.Since(startTime)
	if w.metrics != nil {
		if successCount == len(job.Args.NodeIDs) {
			w.metrics.RecordJobProcessed("template_sync", latency)
		} else {
			w.metrics.RecordJobFailed()
		}
	}

	w.logger.InfoContext(ctx, "template sync completed",
		"job_id", jobID,
		"template_id", template.ID,
		"success_count", successCount,
		"total_nodes", len(job.Args.NodeIDs),
		"latency_ms", latency.Milliseconds(),
	)

	// Return error if any node failed
	if len(syncErrors) > 0 {
		return fmt.Errorf("template sync partially failed: %d/%d nodes failed", len(syncErrors), len(job.Args.NodeIDs))
	}

	return nil
}

func (w *TemplateSyncWorker) syncTemplateToNode(ctx context.Context, template *models.OSTemplate, nodeID string, force bool, jobID string) error {
	w.logger.InfoContext(ctx, "syncing template to node",
		"template_id", template.ID,
		"node_id", nodeID,
		"job_id", jobID,
	)

	// Update sync status to syncing
	w.updateSyncStatus(ctx, template.ID, nodeID, "syncing", "")

	node, err := w.nodeRepo.GetByID(ctx, nodeID)
	if err != nil {
		w.updateSyncStatus(ctx, template.ID, nodeID, "error", "Node not found")
		return fmt.Errorf("node not found: %w", err)
	}

	if node.Status != models.NodeStatusActive {
		w.updateSyncStatus(ctx, template.ID, nodeID, "error", "Node is not active")
		return fmt.Errorf("node %s is not active", nodeID)
	}

	// Drive the node's agent to actually download + checksum the template image
	// into its local cache (idempotent). This replaces the previous simulated sleep.
	if globalWorkerContext == nil || globalWorkerContext.AgentClient == nil {
		w.updateSyncStatus(ctx, template.ID, nodeID, "error", "agent client unavailable")
		return fmt.Errorf("agent client unavailable")
	}
	client, err := globalWorkerContext.AgentClient.GetClient(node.ID, node.IPAddress)
	if err != nil {
		w.updateSyncStatus(ctx, template.ID, nodeID, "error", err.Error())
		return fmt.Errorf("failed to connect to node agent: %w", err)
	}

	// Template images can be large; allow a generous timeout for the download.
	syncCtx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()

	// An image uploaded to the panel is copied over from here.
	if sha, name, ok := models.SplitUploadImageRef(template.ImagePath); ok {
		if err := PushUploadedImage(agentAuthContext(syncCtx, node), client, sha, name); err != nil {
			w.updateSyncStatus(ctx, template.ID, nodeID, "error", err.Error())
			return err
		}
		w.updateSyncStatusChecksum(ctx, template.ID, nodeID, "available", "", sha)
		return nil
	}
	req := &pb.SyncTemplateRequest{ImageUrl: template.ImagePath}
	// An agent from before checksums compares the unpacked image, which is
	// not what a published checksum is of.
	if template.ChecksumSHA256 != "" && agentHasFeature(agentAuthContext(syncCtx, node), client, "template_checksum") {
		req.ExpectedChecksum = template.ChecksumSHA256
	}
	resp, err := client.SyncTemplate(agentAuthContext(syncCtx, node), req)
	if err != nil {
		w.updateSyncStatus(ctx, template.ID, nodeID, "error", err.Error())
		return fmt.Errorf("template sync RPC failed: %w", err)
	}
	if !resp.Success {
		msg := "unknown error"
		if resp.Error != nil {
			msg = resp.Error.Message
		}
		w.updateSyncStatus(ctx, template.ID, nodeID, "error", msg)
		return fmt.Errorf("template sync failed on node %s: %s", nodeID, msg)
	}

	w.logger.InfoContext(ctx, "template cached on node",
		"template_id", template.ID,
		"node_id", nodeID,
		"local_path", resp.LocalPath,
		"size_bytes", resp.SizeBytes,
		"checksum", resp.Checksum,
	)
	w.updateSyncStatusChecksum(ctx, template.ID, nodeID, "available", "", req.ExpectedChecksum)
	return nil
}

func (w *TemplateSyncWorker) updateSyncStatus(ctx context.Context, templateID, nodeID string, status string, errorMsg string) error {
	return w.updateSyncStatusChecksum(ctx, templateID, nodeID, status, errorMsg, "")
}

// updateSyncStatusChecksum records where a node stands with an image; an
// available copy also records the checksum it was checked against.
func (w *TemplateSyncWorker) updateSyncStatusChecksum(ctx context.Context, templateID, nodeID, status, errorMsg, checksum string) error {
	var synced *time.Time
	if status == "available" {
		now := time.Now()
		synced = &now
	}
	return w.db.WithContext(ctx).Exec(`INSERT INTO template_node_status (template_id, node_id, status, error_msg, synced_at, checksum, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT (template_id, node_id) DO UPDATE SET status = EXCLUDED.status, error_msg = EXCLUDED.error_msg,
			synced_at = COALESCE(EXCLUDED.synced_at, template_node_status.synced_at),
			checksum = CASE WHEN EXCLUDED.status = 'available' THEN EXCLUDED.checksum ELSE template_node_status.checksum END,
			updated_at = CURRENT_TIMESTAMP`,
		templateID, nodeID, status, errorMsg, synced, checksum).Error
}

// RestoreWorker restores a VM disk from a backup via the agent RestoreDisk RPC.
type RestoreWorker struct {
	river.WorkerDefaults[RestoreJob]
	logger      *slog.Logger
	agentClient *AgentClient
	metrics     *MetricsCollector
}

func NewRestoreWorker(logger *slog.Logger) *RestoreWorker {
	w := &RestoreWorker{logger: logger}
	if globalWorkerContext != nil {
		w.agentClient = globalWorkerContext.AgentClient
		w.metrics = globalWorkerContext.Metrics
	}
	return w
}

// Work runs a restore and records how it ended in the VM's activity, where its
// owner looks: a restore that fails for good is never a silent cancel.
func (w *RestoreWorker) Work(ctx context.Context, job *river.Job[RestoreJob]) error {
	err := w.run(ctx, job)
	noteRestore(ctx, job.JobRow, job.Args.VMID, map[string]any{"backup_id": job.Args.BackupID}, err)
	return err
}

func (w *RestoreWorker) run(ctx context.Context, job *river.Job[RestoreJob]) error {
	if globalWorkerContext == nil {
		return fmt.Errorf("worker context not initialized")
	}
	// fail ends an attempt: a failure that will not change, or the last try,
	// cancels the job instead of leaving River to repeat the download.
	fail := func(permanent bool, err error) error {
		if permanent || lastDiskAttempt(job.Attempt, job.MaxAttempts) {
			return river.JobCancel(err)
		}
		return err
	}
	vm, err := globalWorkerContext.VMRepo.GetByID(ctx, job.Args.VMID)
	if err != nil {
		return fail(errors.Is(err, gorm.ErrRecordNotFound), fmt.Errorf("failed to get VM: %w", err))
	}
	if MigrationActive(ctx, vm.ID) {
		return river.JobSnooze(30 * time.Second)
	}
	node, err := globalWorkerContext.NodeRepo.GetByID(ctx, currentNode(vm, job.Args.NodeID))
	if err != nil {
		return fail(errors.Is(err, gorm.ErrRecordNotFound), fmt.Errorf("failed to get node: %w", err))
	}
	if node.Status != models.NodeStatusActive {
		return fail(false, fmt.Errorf("node %s is not active (status: %s)", node.ID, node.Status))
	}
	var store *pb.ObjectStore
	if !job.Args.NodeStore {
		if store, _, err = panelObjectStore(ctx, job.Args.DestinationID); err != nil {
			return fail(false, fmt.Errorf("the backup destination saved in the panel cannot be read: %w", err))
		}
	}
	client, err := w.agentClient.GetClient(node.ID, node.IPAddress)
	if err != nil {
		return fail(false, err)
	}
	// An older agent would ignore what it does not know: restore an
	// incremental backup's top alone, or read its own store instead.
	for _, f := range []struct {
		need bool
		name string
	}{{needsFeature(store) != "", featureBackupTargets}, {len(job.Args.Layers) > 0, featureIncrementalBackup},
		{job.Args.Encrypted, featureBackupEncryption}} {
		if !f.need {
			continue
		}
		has, ferr := agentHas(ctx, client, node, f.name)
		if ferr != nil {
			return fail(false, fmt.Errorf("could not ask node %s what its agent can do: %w", node.Name, ferr))
		}
		if !has {
			return river.JobCancel(fmt.Errorf("the agent on node %s is older than the panel and cannot restore this backup; update it under Nodes and try again", node.Name))
		}
	}
	// A VM told to stop may still be shutting down, whatever the panel says:
	// wait for its node to report it off.
	if err := waitStopped(ctx, client, node, vm.ID, shutOffWait); err != nil {
		return fail(errors.Is(err, errVMNotOff), err)
	}

	resp, err := client.RestoreDisk(agentAuthContext(ctx, node), restoreDiskRequest(vm.ID, job.Args, store))
	if err != nil {
		// Sent without source_key, a backup of several disks is refused by an
		// agent too old to restore them all, instead of half restored.
		if len(job.Args.Disks) > 1 && status.Code(err) == codes.InvalidArgument {
			return river.JobCancel(fmt.Errorf("the agent on node %s is older than the panel and cannot restore a backup of several disks; update it and try again", node.Name))
		}
		return fail(permanentDiskFailure(err, nil), fmt.Errorf("error restoring disk: %w", err))
	}
	if !resp.Success {
		msg := "disk restore failed"
		if resp.Error != nil {
			msg = resp.Error.GetMessage()
		}
		// An earlier try is still writing the disks on the node (the panel
		// restarted, or lost the connection). It has not failed: ask again later.
		if disksBusyOnNode(msg) && time.Since(job.CreatedAt) < 2*diskTransferTimeout {
			return river.JobSnooze(2 * time.Minute)
		}
		return river.JobCancel(fmt.Errorf("disk restore failed: %s", msg))
	}
	// The VM's snapshots lived in the disks just replaced.
	dropSnapshotRecords(ctx, vm.ID, w.logger)
	resetBackupChain(ctx, vm.ID)

	w.logger.InfoContext(ctx, "restore completed",
		"vm_id", vm.ID, "backup_id", job.Args.BackupID, "bytes", resp.BytesRestored)
	return nil
}

// restoreDiskRequest asks the node to restore a backup in place: its primary
// disk by source_key, as every agent understands, or every disk of a backup of
// several.
func restoreDiskRequest(vmID string, job RestoreJob, store *pb.ObjectStore) *pb.RestoreDiskRequest {
	req := &pb.RestoreDiskRequest{VmId: vmID, SourceKey: job.SourceKey, ExpectedChecksum: job.Checksum, ObjectStore: store}
	if len(job.Disks) > 1 || len(job.Layers) > 0 {
		req.SourceKey, req.ExpectedChecksum = "", ""
		for _, d := range job.Disks {
			req.Disks = append(req.Disks, &pb.BackupDiskFile{Target: d.Target, Key: d.Key, Checksum: d.Checksum, Layers: layersProto(job.Layers[d.Target])})
		}
	}
	return req
}

// shutOffWait is how long a restore, or a stop the node answered as done,
// waits for the node to report the VM shut off: about what a graceful stop on
// the node waits for the guest. A var for tests.
var shutOffWait = 2 * time.Minute

// errVMNotOff ends a restore whose VM is still on: its disks cannot be
// replaced under it.
var errVMNotOff = errors.New("the VM is not shut off, so nothing was restored: stop it, wait until it shows as stopped, then restore again")

// WaitStopped is waitStopped for a caller whose ctx already carries the
// node's credentials, waiting as long as a graceful stop may take.
func WaitStopped(ctx context.Context, client pb.NodeAgentClient, vmID string) error {
	return waitStopped(ctx, client, nil, vmID, shutOffWait)
}

// waitStopped waits up to wait for the node to report the VM shut off. At the
// end it is errVMNotOff, or the last error reading the VM's state.
func waitStopped(ctx context.Context, client pb.NodeAgentClient, node *models.Node, vmID string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		st, err := client.GetVMStatus(agentAuthContext(ctx, node), &pb.VMStatusRequest{VmId: vmID})
		if err == nil && st.GetState() == pb.VMState_VM_STATE_STOPPED {
			return nil
		}
		if !time.Now().Before(deadline) {
			if err != nil {
				return fmt.Errorf("could not read the VM's state on its node: %w", err)
			}
			return errVMNotOff
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(3*time.Second, time.Until(deadline))):
		}
	}
}

// noteRestore records in the VM's activity a restore that finished, or that
// failed for good. details names what was restored.
func noteRestore(ctx context.Context, job *rivertype.JobRow, vmID string, details map[string]any, err error) {
	action := "vm.restore_completed"
	if err != nil {
		if !tryFailed(ctx.Err(), err) || !(isJobCancel(err) || lastTry(job)) {
			return // it will be tried again, or was stopped from outside
		}
		action, details["reason"] = "vm.restore_failed", restoreFailure(err)
	}
	noteVMActivity(ctx, vmID, action, details)
}

// restoreFailure is why a restore failed, in words the VM's owner may read.
// The node's own can name hosts and storage; staff get those in their alert.
func restoreFailure(err error) string {
	if errors.Is(err, errVMNotOff) || strings.Contains(err.Error(), "must be stopped") {
		return errVMNotOff.Error()
	}
	return "the restore did not complete; staff have been told"
}

// noteVMActivity adds an entry to the VM's activity log. Best-effort: what it
// records has already happened.
func noteVMActivity(ctx context.Context, vmID, action string, details map[string]any) {
	if globalWorkerContext == nil || globalWorkerContext.DB == nil {
		return
	}
	entry := &models.AuditLog{Action: action, ResourceType: "vm", ResourceID: &vmID, Details: details}
	// No address: nobody's request did this, and the column takes none empty.
	if err := globalWorkerContext.DB.WithContext(context.WithoutCancel(ctx)).Omit("ip_address").Create(entry).Error; err != nil {
		slog.Default().WarnContext(ctx, "could not record VM activity", "vm_id", vmID, "action", action, "error", err)
	}
}

// dropSnapshotRecords forgets a VM's snapshots after its disks were replaced
// (a reinstall or a restore): they were inside the old images.
func dropSnapshotRecords(ctx context.Context, vmID string, logger *slog.Logger) {
	if globalWorkerContext == nil || globalWorkerContext.DB == nil {
		return
	}
	res := globalWorkerContext.DB.WithContext(ctx).Where("vm_id = ?", vmID).Delete(&models.Snapshot{})
	if res.Error != nil {
		logger.ErrorContext(ctx, "could not remove the records of a replaced disk's snapshots", "vm_id", vmID, "error", res.Error)
	} else if res.RowsAffected > 0 {
		logger.InfoContext(ctx, "snapshots removed with the disk they were in", "vm_id", vmID, "count", res.RowsAffected)
	}
}

// Timeout overrides River's 1-minute default: a disk export + object-storage
// upload of a multi-GB image routinely exceeds a minute, and letting the job ctx
// cancel mid-transfer both fails the backup and orphans the qemu-img process
// (which then holds the disk lock and blocks retries).
// The node compresses at single-digit MiB/s, so a 90 GB disk needs hours. A
// deadline shorter than the work destroys an export that was going to succeed,
// and the job is a background one — waiting costs nothing that failing does not
// cost more.
func (w *RestoreWorker) Timeout(*river.Job[RestoreJob]) time.Duration { return 8 * time.Hour }

// BackupWorker handles VM backup operations
// Queue: batch (10 workers)
type BackupWorker struct {
	river.WorkerDefaults[BackupJob]
	logger     *slog.Logger
	jobManager *JobManager
	metrics    *MetricsCollector
}

// NewBackupWorker creates a new backup worker
func NewBackupWorker(logger *slog.Logger) *BackupWorker {
	w := &BackupWorker{
		logger: logger,
	}

	if globalWorkerContext != nil {
		w.jobManager = NewJobManager(globalWorkerContext.DB)
		w.metrics = globalWorkerContext.Metrics
	}

	return w
}

// Timeout overrides River's 1-minute default for the same reason as
// RestoreWorker: a disk export + upload of a multi-GB image exceeds a minute and
// must not be cancelled mid-transfer (which orphans qemu-img and locks the disk).
// The node compresses at single-digit MiB/s, so a 90 GB disk needs hours. A
// deadline shorter than the work destroys an export that was going to succeed,
// and the job is a background one — waiting costs nothing that failing does not
// cost more.
func (w *BackupWorker) Timeout(*river.Job[BackupJob]) time.Duration { return 8 * time.Hour }

// fail ends a backup attempt and writes the reason on the backup's row. A
// failure that will not change, or the last attempt, cancels the job: left to
// River it would be retried, and every retry exports the whole disk again.
func (w *BackupWorker) fail(ctx context.Context, job *river.Job[BackupJob], permanent bool, reason string) error {
	final := permanent || lastDiskAttempt(job.Attempt, job.MaxAttempts)
	recordBackupOutcome(ctx, job.Args.BackupID, final, reason)
	if w.metrics != nil {
		if final {
			w.metrics.RecordJobFailed()
		} else {
			w.metrics.RecordJobRetried()
		}
	}
	w.logger.ErrorContext(ctx, "backup failed",
		"backup_id", job.Args.BackupID, "vm_id", job.Args.VMID, "attempt", job.Attempt, "final", final, "reason", reason)
	if final {
		return river.JobCancel(errors.New(reason))
	}
	return errors.New(reason)
}

// Work implements the backup job handler
func (w *BackupWorker) Work(ctx context.Context, job *river.Job[BackupJob]) error {
	startTime := time.Now()
	jobID := fmt.Sprintf("%d", job.ID)

	w.logger.InfoContext(ctx, "processing backup",
		"job_id", jobID,
		"vm_id", job.Args.VMID,
		"backup_type", job.Args.BackupType,
		"destination", job.Args.Destination,
		"attempt", job.Attempt,
	)

	if globalWorkerContext == nil {
		return fmt.Errorf("worker context not initialized")
	}

	if err := ValidateBackupType(job.Args.BackupType); err != nil {
		return w.fail(ctx, job, true, err.Error())
	}

	vm, err := globalWorkerContext.VMRepo.GetByIDWithNode(ctx, job.Args.VMID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return w.fail(ctx, job, true, "the VM no longer exists")
		}
		return w.fail(ctx, job, false, fmt.Sprintf("failed to get VM: %v", err))
	}

	// A restore is replacing the disks this would copy.
	if MigrationActive(ctx, vm.ID) || RestoreActive(ctx, globalWorkerContext.DB, vm.ID) {
		return river.JobSnooze(time.Minute)
	}
	// The rescue system's disk is attached then, and is no part of the VM.
	if vm.RescueMode && vm.RescueKind == models.RescueKindImage {
		return w.fail(ctx, job, true, "the VM is in rescue mode; back it up once it is out of rescue mode")
	}
	node, err := globalWorkerContext.NodeRepo.GetByID(ctx, vm.NodeID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return w.fail(ctx, job, true, "the VM's node no longer exists")
		}
		return w.fail(ctx, job, false, fmt.Sprintf("failed to get node: %v", err))
	}

	if node.Status != models.NodeStatusActive {
		return w.fail(ctx, job, false, fmt.Sprintf("node %s is not active (status: %s)", node.Name, node.Status))
	}

	// A destination that is saved but cannot be read must stop the backup, not
	// send it quietly to whatever the node has in its environment file. Tried
	// again all the same: nothing has been exported yet, and the reason may be
	// the database not answering for a moment.
	store, destinationID, err := panelObjectStore(ctx, job.Args.DestinationID)
	if err != nil {
		return w.fail(ctx, job, false, fmt.Sprintf("the backup destination saved in the panel cannot be read: %v", err))
	}

	// A scheduled backup waits for the window, and every backup for a free
	// export slot on its node. Waiting is a snooze: it uses up no try.
	if job.Args.BackupID != "" {
		policy := LoadBackupPolicy(ctx, globalWorkerContext.DB)
		now := time.Now()
		if wait := policy.UntilWindow(now); job.Args.Scheduled && wait > 0 {
			w.noteQueued(ctx, job.Args.BackupID, fmt.Sprintf("Waiting for the backup window, which opens at %s.", policy.WindowStart))
			return river.JobSnooze(wait)
		}
		claimed, err := claimBackupSlot(ctx, globalWorkerContext.DB, job.Args.BackupID, node.ID, policy.NodeLimit(), now)
		if err != nil {
			return w.fail(ctx, job, false, fmt.Sprintf("could not count the backups running on node %s: %v", node.Name, err))
		}
		if !claimed {
			w.noteQueued(ctx, job.Args.BackupID, fmt.Sprintf("Queued: its node is already running %d backups at once.", policy.NodeLimit()))
			return river.JobSnooze(backupSlotRecheck)
		}
	}

	client, err := globalWorkerContext.AgentClient.GetClient(node.ID, node.IPAddress)
	if err != nil {
		return w.fail(ctx, job, false, err.Error())
	}
	// An older agent ignores a destination kind it does not know and would
	// write to its own storage instead.
	if f := needsFeature(store); f != "" {
		has, ferr := agentHas(ctx, client, node, f)
		if ferr != nil {
			return w.fail(ctx, job, false, fmt.Sprintf("could not ask node %s what its agent can do: %v", node.Name, ferr))
		}
		if !has {
			return w.fail(ctx, job, true, fmt.Sprintf("the agent on node %s is older than the panel and cannot write to an SFTP server or a mounted directory; update it under Nodes", node.Name))
		}
	}
	// An agent that cannot encrypt would write in the clear all the same. The
	// backup is still made, a copy being worth more than none, and says so.
	clearNote := ""
	if store.GetEncryption() != nil {
		has, ferr := agentHas(ctx, client, node, featureBackupEncryption)
		if ferr != nil {
			return w.fail(ctx, job, false, fmt.Sprintf("could not ask node %s what its agent can do: %v", node.Name, ferr))
		}
		if !has {
			clearNote = fmt.Sprintf("Not encrypted: the agent on node %s is older than the panel; update it under Nodes.", node.Name)
		}
	}

	// Full-disk backup (the only type real flows enqueue) exports every disk
	// via BackupDisk below; the node holds a running VM's disks still on
	// temporary overlays while it copies them, freezing the guest when its agent
	// answers. No libvirt snapshot is kept: imported domains have no snapshot
	// metadata and CreateSnapshot hangs/errors on them.
	var snapshotName string
	if job.Args.BackupType == BackupTypeSnapshot {
		req := &pb.SnapshotRequest{
			VmId:        vm.ID,
			Operation:   pb.SnapshotOperationType_SNAPSHOT_OPERATION_TYPE_CREATE,
			Name:        fmt.Sprintf("backup_%s_%d", job.Args.BackupType, time.Now().Unix()),
			Description: fmt.Sprintf("Backup job %s for VM %s", jobID, vm.ID),
			Quiesce:     true,
		}

		resp, err := client.CreateSnapshot(agentAuthContext(ctx, node), req)
		if err != nil {
			return w.fail(ctx, job, permanentDiskFailure(err, nil), fmt.Sprintf("error creating snapshot: %v", err))
		}
		if !resp.Success {
			return w.fail(ctx, job, true, agentFailureMessage(resp.Error, "snapshot creation failed"))
		}

		// Reap the snapshot this attempt created, on every return path. Without
		// this, each retry leaks a host snapshot (fresh name per attempt) and
		// even successful backups leave it behind.
		snapshotName = resp.Snapshot.GetSnapshotId()
		defer func() {
			reapCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, delErr := client.CreateSnapshot(agentAuthContext(reapCtx, node), &pb.SnapshotRequest{
				VmId:       vm.ID,
				Operation:  pb.SnapshotOperationType_SNAPSHOT_OPERATION_TYPE_DELETE,
				SnapshotId: snapshotName,
			}); delErr != nil {
				w.logger.WarnContext(ctx, "failed to reap backup snapshot", "vm_id", vm.ID, "snapshot", snapshotName, "error", delErr)
			}
		}()
	}

	// Export the actual disk image and upload it to object storage VIA THE AGENT
	// (the agent has the disk file). The destination travels with the request,
	// so the node needs no storage keys of its own.
	backupResp, err := client.BackupDisk(agentAuthContext(ctx, node), &pb.BackupDiskRequest{
		VmId:            vm.ID,
		DestinationKey:  job.Args.Destination,
		Compress:        job.Args.Compression != "none",
		Compression:     job.Args.Compression,
		AllDisks:        true,
		ObjectStore:     store,
		Checkpoint:      job.Args.Checkpoint,
		IncrementalFrom: job.Args.IncrementalFrom,
	})
	if err != nil {
		return w.fail(ctx, job, permanentDiskFailure(err, nil), fmt.Sprintf("failed to back up disk: %v", err))
	}
	if !backupResp.Success {
		return w.fail(ctx, job, permanentDiskFailure(nil, backupResp.Error), agentFailureMessage(backupResp.Error, "disk backup failed"))
	}

	// Where the file went decides who can restore and delete it later. An agent
	// that predates the destination ignored it and used its own storage.
	location := models.BackupStoreNode
	if store != nil && backupResp.GetUsedRequestStore() {
		location = models.BackupStoreDestination
	} else if store != nil {
		w.logger.WarnContext(ctx, "the node's agent is older than the panel and kept this backup in its own storage, not the destination set in the panel",
			"backup_id", job.Args.BackupID, "node", node.Name)
	}

	if job.Args.BackupID != "" {
		completedAt := time.Now()
		done := completedBackup(backupResp)
		done.StorageProvider, done.CompletedAt = location, &completedAt
		if location != models.BackupStoreNode {
			done.StorageProvider = store.GetKind()
			if done.StorageProvider == "" {
				done.StorageProvider = models.BackupStoreDestination
			}
			done.DestinationID = &destinationID
		}
		done.NodeID = &node.ID
		chainResult(done, job.Args, backupResp)
		if store.GetEncryption() != nil && done.EncryptionKeyID == "" {
			if clearNote == "" {
				clearNote = "Not encrypted: the node stored it in the clear."
			}
			done.ModeNote = strings.TrimSpace(done.ModeNote + " " + clearNote)
		}
		if len(done.Disks) == 0 && hasDataDisks(ctx, vm.ID) {
			// An agent that predates whole-VM backups copied the first disk only.
			done.ErrorMessage = "Only the first disk was backed up: the node's agent is older than the panel. Update it to include the VM's other disks."
		}
		if err := globalWorkerContext.DB.WithContext(ctx).
			Model(&models.Backup{ID: job.Args.BackupID}).
			Select("status", "storage_provider", "size", "checksum", "error_message", "completed_at", "disks", "consistency", "compression",
				"destination_id", "node_id", "mode", "parent_id", "chain_id", "checkpoint", "mode_note", "encryption_key_id").
			Updates(done).Error; err != nil {
			w.logger.WarnContext(ctx, "failed to update completed backup metadata",
				"backup_id", job.Args.BackupID,
				"error", err,
			)
		}
		backupDone(ctx, job.Args.BackupID, "")
	}

	latency := time.Since(startTime)
	if w.metrics != nil {
		w.metrics.RecordJobProcessed("backup", latency)
	}

	w.logger.InfoContext(ctx, "backup completed successfully",
		"job_id", jobID,
		"vm_id", vm.ID,
		"snapshot_id", snapshotName,
		"backup_type", job.Args.BackupType,
		"backup_id", job.Args.BackupID,
		"backup_size", backupResp.SizeBytes,
		"stored_in", location,
		"latency_ms", latency.Milliseconds(),
	)

	return nil
}

// backupSlotRecheck is how often a backup queued behind its node's limit
// looks for a free slot.
const backupSlotRecheck = 2 * time.Minute

// noteQueued says on a pending backup's row why it has not started.
func (w *BackupWorker) noteQueued(ctx context.Context, backupID, why string) {
	if err := globalWorkerContext.DB.WithContext(ctx).Model(&models.Backup{}).
		Where("id = ? AND status = ?", backupID, models.BackupStatusPending).
		Update("error_message", why).Error; err != nil {
		w.logger.WarnContext(ctx, "could not note why a backup waits", "backup_id", backupID, "error", err)
	}
}

// completedBackup is what a finished export records on the backup's row.
func completedBackup(resp *pb.BackupDiskResponse) *models.Backup {
	b := &models.Backup{
		Status:      models.BackupStatusCompleted,
		Size:        resp.GetSizeBytes(),
		Checksum:    resp.GetChecksum(),
		Compression: resp.GetCompression(),
		Consistency: resp.GetConsistency(),
	}
	if b.Compression == "" {
		b.Compression = "gzip" // an older agent always compressed with zlib
	}
	if b.Consistency == "" {
		b.Consistency = models.BackupConsistencyLive
	}
	if len(resp.GetDisks()) > 0 {
		b.Size = 0
		// One key encrypts every disk of a backup.
		b.EncryptionKeyID = resp.GetDisks()[0].GetEncryptionKeyId()
		for _, d := range resp.GetDisks() {
			b.Disks = append(b.Disks, models.BackupDisk{Target: d.GetTarget(), Key: d.GetKey(), Size: d.GetSizeBytes(),
				Checksum: d.GetChecksum(), VirtualSize: d.GetVirtualSizeBytes()})
			b.Size += d.GetSizeBytes()
		}
	}
	return b
}

// chainResult records what the node made: an incremental backup on the parent
// asked for, or a full one starting its own chain, with the checkpoint it left.
func chainResult(done *models.Backup, job BackupJob, resp *pb.BackupDiskResponse) {
	done.Mode, done.Checkpoint, done.ModeNote = models.BackupModeFull, resp.GetCheckpoint(), resp.GetModeNote()
	done.ParentID, done.ChainID = nil, &job.BackupID
	if resp.GetMode() == models.BackupModeIncremental && job.ParentID != "" && job.ChainID != "" {
		parent, chain := job.ParentID, job.ChainID
		done.Mode, done.ParentID, done.ChainID = models.BackupModeIncremental, &parent, &chain
	}
	if job.Checkpoint != "" && resp.GetMode() == "" {
		done.ModeNote = "Full backup: the node's agent is older than the panel and makes full backups only. Update it under Nodes."
	}
}

// hasDataDisks reports whether the panel knows of disks on the VM besides its
// primary one.
func hasDataDisks(ctx context.Context, vmID string) bool {
	var n int64
	if err := globalWorkerContext.DB.WithContext(ctx).Table("vm_disks").
		Where("vm_id = ? AND deleted_at IS NULL", vmID).Count(&n).Error; err != nil {
		return false
	}
	return n > 0
}

// ImageWorker captures a VM's disk to a standalone object-storage image. It
// reuses the agent BackupDisk export (ConvertCompressed → Upload → checksum),
// writing the result back to an images row instead of a backups row. Unlike a
// backup, the resulting object is not FK-tied to the VM, so it survives the VM's
// deletion and can seed a new VM.
type ImageWorker struct {
	river.WorkerDefaults[ImageJob]
	logger  *slog.Logger
	metrics *MetricsCollector
}

// NewImageWorker creates a new image-capture worker.
func NewImageWorker(logger *slog.Logger) *ImageWorker {
	w := &ImageWorker{logger: logger}
	if globalWorkerContext != nil {
		w.metrics = globalWorkerContext.Metrics
	}
	return w
}

// Timeout mirrors BackupWorker: a multi-GB disk export + upload exceeds River's
// 1-minute default and must not be cancelled mid-transfer.
// The node compresses at single-digit MiB/s, so a 90 GB disk needs hours. A
// deadline shorter than the work destroys an export that was going to succeed,
// and the job is a background one — waiting costs nothing that failing does not
// cost more.
func (w *ImageWorker) Timeout(*river.Job[ImageJob]) time.Duration { return 8 * time.Hour }

// markImageFailed records a terminal failure on the image row.
func markImageFailed(ctx context.Context, imageID, msg string) {
	if globalWorkerContext == nil || imageID == "" {
		return
	}
	_ = globalWorkerContext.DB.WithContext(ctx).
		Model(&models.Image{}).
		Where("id = ?", imageID).
		Updates(map[string]interface{}{
			"status":        models.ImageStatusFailed,
			"error_message": msg,
		}).Error
}

// Work implements the image-capture job handler.
func (w *ImageWorker) Work(ctx context.Context, job *river.Job[ImageJob]) error {
	startTime := time.Now()
	if globalWorkerContext == nil {
		return fmt.Errorf("worker context not initialized")
	}

	vm, err := globalWorkerContext.VMRepo.GetByIDWithNode(ctx, job.Args.VMID)
	if err != nil {
		markImageFailed(ctx, job.Args.ImageID, "source VM not found")
		return river.JobCancel(fmt.Errorf("failed to get VM: %w", err))
	}
	node, err := globalWorkerContext.NodeRepo.GetByID(ctx, vm.NodeID)
	if err != nil {
		markImageFailed(ctx, job.Args.ImageID, "source node not found")
		return river.JobCancel(fmt.Errorf("failed to get node: %w", err))
	}
	if node.Status != models.NodeStatusActive {
		return fmt.Errorf("node %s is not active (status: %s)", node.ID, node.Status)
	}

	client, err := globalWorkerContext.AgentClient.GetClient(node.ID, node.IPAddress)
	if err != nil {
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return err
	}

	// Reuse the exact backup export path: crash-consistent qcow2 copy, compressed,
	// uploaded to object storage, checksummed. Target key is the image's key.
	resp, err := client.BackupDisk(agentAuthContext(ctx, node), &pb.BackupDiskRequest{
		VmId:           vm.ID,
		DestinationKey: job.Args.Destination,
		Compress:       true,
	})
	if err != nil || !resp.Success {
		// Like a backup: only a failure that can clear on its own is tried
		// again, and never more than a few times. Each try exports the disk.
		permanent, msg := permanentDiskFailure(err, nil), ""
		if err != nil {
			msg = err.Error()
		} else {
			permanent, msg = permanentDiskFailure(nil, resp.Error), agentFailureMessage(resp.Error, "disk export failed")
		}
		if !permanent && !lastDiskAttempt(job.Attempt, job.MaxAttempts) {
			if w.metrics != nil {
				w.metrics.RecordJobRetried()
			}
			return fmt.Errorf("image capture failed, will be tried again: %s", msg)
		}
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		markImageFailed(ctx, job.Args.ImageID, msg)
		return river.JobCancel(fmt.Errorf("image capture failed: %s", msg))
	}

	if err := globalWorkerContext.DB.WithContext(ctx).
		Model(&models.Image{}).
		Where("id = ?", job.Args.ImageID).
		Updates(map[string]interface{}{
			"status":     models.ImageStatusAvailable,
			"size_bytes": resp.SizeBytes,
			"checksum":   resp.Checksum,
		}).Error; err != nil {
		w.logger.WarnContext(ctx, "failed to update completed image metadata",
			"image_id", job.Args.ImageID, "error", err)
	}

	if w.metrics != nil {
		w.metrics.RecordJobProcessed("image", time.Since(startTime))
	}
	w.logger.InfoContext(ctx, "image captured successfully",
		"image_id", job.Args.ImageID, "vm_id", vm.ID,
		"size", resp.SizeBytes, "latency_ms", time.Since(startTime).Milliseconds())
	return nil
}

func buildBackupArchive(job *river.Job[BackupJob], vmID, snapshotID string) ([]byte, error) {
	manifest := map[string]interface{}{
		"vm_id":          vmID,
		"backup_id":      job.Args.BackupID,
		"snapshot_id":    snapshotID,
		"backup_type":    job.Args.BackupType,
		"compression":    job.Args.Compression,
		"created_at":     time.Now().UTC().Format(time.RFC3339Nano),
		"storage_target": job.Args.Destination,
	}

	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}

	tarBuffer := bytes.NewBuffer(nil)
	tarWriter := tar.NewWriter(tarBuffer)
	header := &tar.Header{
		Name:    "manifest.json",
		Mode:    0o600,
		Size:    int64(len(manifestJSON)),
		ModTime: time.Now(),
	}
	if err := tarWriter.WriteHeader(header); err != nil {
		return nil, err
	}
	if _, err := tarWriter.Write(manifestJSON); err != nil {
		return nil, err
	}
	if err := tarWriter.Close(); err != nil {
		return nil, err
	}

	return compressBackupData(tarBuffer.Bytes(), job.Args.Compression)
}

func compressBackupData(raw []byte, compression string) ([]byte, error) {
	switch compression {
	case "", "none":
		return raw, nil
	case "gzip":
		buf := bytes.NewBuffer(nil)
		gz := gzip.NewWriter(buf)
		if _, err := gz.Write(raw); err != nil {
			_ = gz.Close()
			return nil, err
		}
		if err := gz.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	case "zstd":
		buf := bytes.NewBuffer(nil)
		enc, err := zstd.NewWriter(buf)
		if err != nil {
			return nil, err
		}
		if _, err := io.Copy(enc, bytes.NewReader(raw)); err != nil {
			enc.Close()
			return nil, err
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	default:
		return nil, fmt.Errorf("unsupported compression type: %s", compression)
	}
}

func newBackupStorageClient(provider string) (*sharedstorage.Client, error) {
	resolvedProvider := sharedstorage.ProviderS3
	if strings.EqualFold(provider, string(sharedstorage.ProviderMinIO)) {
		resolvedProvider = sharedstorage.ProviderMinIO
	}

	// Endpoint selection must NOT silently fall through to a lower-priority var
	// when a higher-priority one is set but whitespace-contaminated. Pass the raw
	// value (no trim) so shared normalization rejects whitespace-only/padded
	// endpoints fail-closed instead of reinterpreting them as the SDK default or
	// as an empty slot that drops to S3_ENDPOINT.
	endpoint := firstSetRaw(os.Getenv("STORAGE_ENDPOINT"), os.Getenv("S3_ENDPOINT"))

	// Path-style addressing is the historical production default (MinIO). Only
	// explicitly opt out when the operator sets the flag, to avoid silently
	// breaking existing MinIO callers that omit it.
	usePathStyle := true
	if v, err := boolEnv("STORAGE_USE_PATH_STYLE", "S3_USE_PATH_STYLE"); err != nil {
		return nil, fmt.Errorf("invalid STORAGE_USE_PATH_STYLE/S3_USE_PATH_STYLE: %w", err)
	} else if envSet("STORAGE_USE_PATH_STYLE", "S3_USE_PATH_STYLE") {
		usePathStyle = v
	}

	forceHTTP := false
	if v, err := boolEnv("STORAGE_FORCE_HTTP", "S3_FORCE_HTTP"); err != nil {
		return nil, fmt.Errorf("invalid STORAGE_FORCE_HTTP/S3_FORCE_HTTP: %w", err)
	} else if envSet("STORAGE_FORCE_HTTP", "S3_FORCE_HTTP") {
		forceHTTP = v
	}

	config := &sharedstorage.Config{
		Endpoint:     endpoint,
		AccessKey:    firstNonEmpty(os.Getenv("STORAGE_ACCESS_KEY"), os.Getenv("S3_ACCESS_KEY")),
		SecretKey:    firstNonEmpty(os.Getenv("STORAGE_SECRET_KEY"), os.Getenv("S3_SECRET_KEY")),
		Bucket:       firstNonEmpty(os.Getenv("STORAGE_BUCKET"), os.Getenv("S3_BUCKET")),
		Region:       firstNonEmpty(os.Getenv("STORAGE_REGION"), os.Getenv("S3_REGION"), "us-east-1"),
		Provider:     resolvedProvider,
		ForceHTTP:    forceHTTP,
		UsePathStyle: usePathStyle,
	}

	if config.AccessKey == "" || config.SecretKey == "" || config.Bucket == "" {
		return nil, fmt.Errorf("missing object storage configuration for backup upload")
	}

	return sharedstorage.NewClient(config)
}

// boolEnv reads a boolean storage flag, consulting the given env var names in
// order. Precedence is STORAGE_* before S3_* (first hit wins). A malformed
// explicit value fails closed (error) rather than being coerced.
func boolEnv(keys ...string) (bool, error) {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return strconv.ParseBool(strings.TrimSpace(v))
		}
	}
	return false, nil
}

// envSet reports whether any of the given env vars is set (non-empty). Used to
// distinguish "flag omitted" from "flag explicitly set to false".
func envSet(keys ...string) bool {
	for _, k := range keys {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// firstSetRaw returns the first non-empty (raw, untrimmed) value. Unlike
// firstNonEmpty it does NOT strip surrounding whitespace, so a whitespace-only
// or padded value is treated as "set" and passed through to shared normalization
// for consistent fail-closed handling of the endpoint.
func firstSetRaw(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// ImportWorker handles VM import operations (e.g., from another platform)
// Queue: batch (10 workers)
type ImportWorker struct {
	river.WorkerDefaults[ImportJob]
	logger     *slog.Logger
	jobManager *JobManager
	metrics    *MetricsCollector
}

// NewImportWorker creates a new import worker
func NewImportWorker(logger *slog.Logger) *ImportWorker {
	w := &ImportWorker{
		logger: logger,
	}

	if globalWorkerContext != nil {
		w.jobManager = NewJobManager(globalWorkerContext.DB)
		w.metrics = globalWorkerContext.Metrics
	}

	return w
}

// Work implements the import job handler
func (w *ImportWorker) Work(ctx context.Context, job *river.Job[ImportJob]) error {
	startTime := time.Now()
	jobID := fmt.Sprintf("%d", job.ID)

	w.logger.InfoContext(ctx, "processing import",
		"job_id", jobID,
		"source", job.Args.Source,
		"source_id", job.Args.SourceID,
		"node_id", job.Args.NodeID,
		"user_id", job.Args.UserID,
		"attempt", job.Attempt,
	)

	// Validate import source
	if err := ValidateImportSource(job.Args.Source); err != nil {
		w.logger.ErrorContext(ctx, "invalid import source",
			"error", err,
			"source", job.Args.Source,
		)
		return fmt.Errorf("invalid import source: %w", err)
	}

	// Get dependencies
	if globalWorkerContext == nil {
		return fmt.Errorf("worker context not initialized")
	}

	nodeRepo := globalWorkerContext.NodeRepo
	vmRepo := globalWorkerContext.VMRepo

	// Get node details
	node, err := nodeRepo.GetByID(ctx, job.Args.NodeID)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get node",
			"error", err,
			"node_id", job.Args.NodeID,
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return fmt.Errorf("failed to get node: %w", err)
	}

	if node.Status != models.NodeStatusActive {
		return fmt.Errorf("node %s is not active (status: %s)", node.ID, node.Status)
	}

	// Get gRPC client for node
	client, err := globalWorkerContext.AgentClient.GetClient(node.ID, node.IPAddress)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get agent client",
			"error", err,
			"node_address", node.IPAddress,
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return err
	}

	// Parse metadata if available - declare early so it's available in switch
	var metadata struct {
		Hostname string `json:"hostname"`
		CPU      int    `json:"cpu"`
		RAM      int    `json:"ram"`
		Disk     int    `json:"disk"`
	}

	if len(job.Args.Metadata) > 0 {
		if err := json.Unmarshal(job.Args.Metadata, &metadata); err != nil {
			w.logger.WarnContext(ctx, "failed to parse import metadata",
				"error", err,
			)
		}
	}

	switch job.Args.Source {
	case ImportSourceVirtualizor:
		w.logger.InfoContext(ctx, "importing from external source",
			"source_id", job.Args.SourceID,
			"config_path", job.Args.ConfigPath,
			"disk_path", job.Args.DiskPath,
		)

		// 1. Parse imported XML config
		candidate, err := vmimport.ParseVirtualizorDomainXML(job.Args.ConfigPath)
		if err != nil {
			w.logger.ErrorContext(ctx, "failed to parse imported XML config",
				"error", err,
				"config_path", job.Args.ConfigPath,
			)
			if w.metrics != nil {
				w.metrics.RecordJobFailed()
			}
			return fmt.Errorf("failed to parse imported XML: %w", err)
		}

		w.logger.InfoContext(ctx, "parsed imported config",
			"vm_name", candidate.Name,
			"uuid", candidate.UUID,
			"cpu", candidate.CPU,
			"memory_mb", candidate.Memory,
			"disk_count", len(candidate.Disks),
			"network_count", len(candidate.Networks),
		)

		// 2. Extract VM metadata from parsed config
		metadata.Hostname = candidate.Name
		metadata.CPU = candidate.CPU
		metadata.RAM = candidate.Memory

		// Calculate total disk size from candidate disks
		totalDiskGB := int(candidate.GetTotalDiskSize())
		if totalDiskGB == 0 {
			totalDiskGB = 20 // Default if can't determine
		}
		metadata.Disk = totalDiskGB

		// 3. Import each disk image via agent gRPC
		for i, disk := range candidate.Disks {
			if disk.SourceFile == "" {
				continue
			}

			diskFormat := disk.GetDiskFormatWithFallback()
			if diskFormat == "" {
				diskFormat = "qcow2" // Default format
			}

			// Determine target path for the disk
			targetPath := fmt.Sprintf("/var/lib/libvirt/images/%s-disk%d.%s",
				candidate.UUID, i, diskFormat)

			// Determine action from metadata or default to copy
			action := "copy" // Default action

			w.logger.InfoContext(ctx, "importing disk via agent",
				"vm_id", job.Args.SourceID,
				"source_path", disk.SourceFile,
				"target_path", targetPath,
				"format", diskFormat,
				"action", action,
			)

			// Send disk import command to agent via gRPC
			req := &pb.DiskImportRequest{
				VmId:       job.Args.SourceID,
				SourcePath: disk.SourceFile,
				TargetPath: targetPath,
				Format:     diskFormat,
				Action:     action,
			}

			resp, err := client.ImportDisk(agentAuthContext(ctx, node), req)
			if err != nil {
				w.logger.ErrorContext(ctx, "failed to import disk via agent",
					"error", err,
					"source_path", disk.SourceFile,
				)
				if w.metrics != nil {
					w.metrics.RecordJobFailed()
				}
				return fmt.Errorf("failed to import disk %s: %w", disk.SourceFile, err)
			}

			if !resp.Success {
				w.logger.ErrorContext(ctx, "disk import failed",
					"error_message", resp.Error.GetMessage(),
					"source_path", disk.SourceFile,
				)
				if w.metrics != nil {
					w.metrics.RecordJobFailed()
				}
				return fmt.Errorf("disk import failed for %s: %s", disk.SourceFile, resp.Error.GetMessage())
			}

			w.logger.InfoContext(ctx, "disk imported successfully",
				"imported_path", resp.ImportedPath,
				"size_bytes", resp.SizeBytes,
			)
		}

		// 4. Update VM record with network configuration from parsed XML
		// Networks are extracted from the candidate and will be configured
		// when the VM is started

	case ImportSourceManual:
		w.logger.InfoContext(ctx, "performing manual import",
			"source_id", job.Args.SourceID,
		)
	}

	// Create VM record
	vm := &models.VM{
		UserID:       job.Args.UserID,
		NodeID:       job.Args.NodeID,
		Hostname:     metadata.Hostname,
		OSTemplateID: "", // Will be set after template matching
		Resources: models.Resources{
			CPU:  metadata.CPU,
			RAM:  metadata.RAM,
			Disk: metadata.Disk,
		},
		Status:          models.VMStatusStopped,
		SourceMigration: string(job.Args.Source),
	}

	if err := vmRepo.Create(ctx, vm); err != nil {
		w.logger.ErrorContext(ctx, "failed to create VM record",
			"error", err,
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return fmt.Errorf("failed to create VM record: %w", err)
	}
	// Imported with no firewall rules: its first rule must not turn it into
	// default-deny.
	_ = globalWorkerContext.DB.WithContext(ctx).Exec("UPDATE vms SET firewall_default = ? WHERE id = ?", models.FirewallDefaultAccept, vm.ID).Error

	latency := time.Since(startTime)
	if w.metrics != nil {
		w.metrics.RecordJobProcessed("import", latency)
	}

	w.logger.InfoContext(ctx, "import completed successfully",
		"job_id", jobID,
		"source", job.Args.Source,
		"source_id", job.Args.SourceID,
		"vm_id", vm.ID,
		"latency_ms", latency.Milliseconds(),
	)

	return nil
}

// NetworkConfigWorker handles network configuration operations
// Queue: critical (20 workers)
type NetworkConfigWorker struct {
	river.WorkerDefaults[NetworkConfigJob]
	logger     *slog.Logger
	jobManager *JobManager
	metrics    *MetricsCollector
}

// NetworkConfigJob represents a network configuration job
type NetworkConfigJob struct {
	VMID       string          `json:"vm_id"`
	NodeID     string          `json:"node_id"`
	ConfigType string          `json:"config_type"` // bandwidth, firewall, nat
	Config     json.RawMessage `json:"config,omitempty"`
}

// Kind returns the job kind for network config
func (j NetworkConfigJob) Kind() string {
	return "network_config"
}

// InsertOpts returns insert options for network config (critical queue)
func (j NetworkConfigJob) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       QueueCritical,
		Priority:    PriorityHigh,
		MaxAttempts: NetworkJobMaxAttempts,
	}
}

// NewNetworkConfigWorker creates a new network config worker
func NewNetworkConfigWorker(logger *slog.Logger) *NetworkConfigWorker {
	w := &NetworkConfigWorker{
		logger: logger,
	}

	if globalWorkerContext != nil {
		w.jobManager = NewJobManager(globalWorkerContext.DB)
		w.metrics = globalWorkerContext.Metrics
	}

	return w
}

// Work implements the network config job handler
func (w *NetworkConfigWorker) Work(ctx context.Context, job *river.Job[NetworkConfigJob]) error {
	startTime := time.Now()
	jobID := fmt.Sprintf("%d", job.ID)

	w.logger.InfoContext(ctx, "processing network configuration",
		"job_id", jobID,
		"vm_id", job.Args.VMID,
		"config_type", job.Args.ConfigType,
		"attempt", job.Attempt,
	)

	// Get dependencies
	if globalWorkerContext == nil {
		return fmt.Errorf("worker context not initialized")
	}

	vmRepo := globalWorkerContext.VMRepo
	nodeRepo := globalWorkerContext.NodeRepo

	// Get VM details with networks and firewalls
	vm, err := vmRepo.GetByIDWithRelations(ctx, job.Args.VMID)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get VM",
			"error", err,
			"vm_id", job.Args.VMID,
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}

	// Get node details
	node, err := nodeRepo.GetByID(ctx, job.Args.NodeID)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get node",
			"error", err,
			"node_id", job.Args.NodeID,
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return fmt.Errorf("failed to get node: %w", err)
	}

	if node.Status != models.NodeStatusActive {
		return fmt.Errorf("node %s is not active (status: %s)", node.ID, node.Status)
	}

	// Get gRPC client for node
	client, err := globalWorkerContext.AgentClient.GetClient(node.ID, node.IPAddress)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get agent client",
			"error", err,
			"node_address", node.IPAddress,
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return err
	}

	// Build network config
	config := &pb.VMNetworkConfig{}

	// Parse config based on type
	switch job.Args.ConfigType {
	case "bandwidth":
		var bwConfig struct {
			IngressRateMbps int32 `json:"ingress_rate_mbps"`
			EgressRateMbps  int32 `json:"egress_rate_mbps"`
			BurstSizeMb     int32 `json:"burst_size_mb"`
		}
		if err := json.Unmarshal(job.Args.Config, &bwConfig); err != nil {
			w.logger.ErrorContext(ctx, "failed to parse bandwidth config",
				"error", err,
			)
			return fmt.Errorf("failed to parse bandwidth config: %w", err)
		}
		config.BandwidthLimits = &pb.BandwidthLimit{
			IngressRateMbps: bwConfig.IngressRateMbps,
			EgressRateMbps:  bwConfig.EgressRateMbps,
			BurstSizeMb:     bwConfig.BurstSizeMb,
		}

	case "firewall":
		var fwConfig struct {
			Rules []struct {
				Direction string `json:"direction"`
				Action    string `json:"action"`
				Protocol  string `json:"protocol"`
				SourceIP  string `json:"source_ip"`
				DestPort  string `json:"dest_port"`
				Priority  int32  `json:"priority"`
			} `json:"rules"`
		}
		if err := json.Unmarshal(job.Args.Config, &fwConfig); err != nil {
			w.logger.ErrorContext(ctx, "failed to parse firewall config",
				"error", err,
			)
			return fmt.Errorf("failed to parse firewall config: %w", err)
		}

		for _, rule := range fwConfig.Rules {
			var direction pb.FirewallDirection
			switch rule.Direction {
			case "inbound":
				direction = pb.FirewallDirection_FIREWALL_DIRECTION_INBOUND
			case "outbound":
				direction = pb.FirewallDirection_FIREWALL_DIRECTION_OUTBOUND
			}

			var action pb.FirewallAction
			switch rule.Action {
			case "allow":
				action = pb.FirewallAction_FIREWALL_ACTION_ALLOW
			case "deny":
				action = pb.FirewallAction_FIREWALL_ACTION_DENY
			case "reject":
				action = pb.FirewallAction_FIREWALL_ACTION_REJECT
			}

			config.FirewallRules = append(config.FirewallRules, &pb.FirewallRule{
				Direction:  direction,
				Action:     action,
				Protocol:   rule.Protocol,
				SourceCidr: rule.SourceIP,
				DestPort:   rule.DestPort,
				Priority:   rule.Priority,
			})
		}

	case "nat":
		// NAT/port forwarding configuration
		var natConfig struct {
			Interfaces []struct {
				Name       string `json:"name"`
				Type       string `json:"type"`
				BridgeName string `json:"bridge_name"`
				MacAddress string `json:"mac_address"`
				IpAddress  string `json:"ip_address"`
				Netmask    int32  `json:"netmask"`
				Gateway    string `json:"gateway"`
				UseDhcp    bool   `json:"use_dhcp"`
			} `json:"interfaces"`
		}
		if err := json.Unmarshal(job.Args.Config, &natConfig); err != nil {
			w.logger.ErrorContext(ctx, "failed to parse NAT config",
				"error", err,
			)
			return fmt.Errorf("failed to parse NAT config: %w", err)
		}

		for _, iface := range natConfig.Interfaces {
			var ifaceType pb.NetworkInterfaceType
			switch iface.Type {
			case "bridge":
				ifaceType = pb.NetworkInterfaceType_NETWORK_INTERFACE_TYPE_BRIDGE
			case "macvtap":
				ifaceType = pb.NetworkInterfaceType_NETWORK_INTERFACE_TYPE_MACVTAP
			case "user":
				ifaceType = pb.NetworkInterfaceType_NETWORK_INTERFACE_TYPE_USER
			case "passthrough":
				ifaceType = pb.NetworkInterfaceType_NETWORK_INTERFACE_TYPE_PASSTHROUGH
			}

			config.Interfaces = append(config.Interfaces, &pb.NetworkInterface{
				Name:       iface.Name,
				Type:       ifaceType,
				BridgeName: iface.BridgeName,
				MacAddress: iface.MacAddress,
				IpAddress:  iface.IpAddress,
				Netmask:    iface.Netmask,
				Gateway:    iface.Gateway,
				UseDhcp:    iface.UseDhcp,
			})
		}
	}

	// Apply network config via gRPC
	req := &pb.NetworkConfigRequest{
		VmId:       vm.ID,
		Config:     config,
		ReplaceAll: true,
	}

	resp, err := client.ApplyNetworkConfig(agentAuthContext(ctx, node), req)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to apply network config",
			"error", err,
			"vm_id", vm.ID,
		)

		if IsRetryableError(err) {
			if w.metrics != nil {
				w.metrics.RecordJobRetried()
			}
			return fmt.Errorf("retryable error applying network config: %w", err)
		}

		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return river.JobCancel(fmt.Errorf("non-retryable error applying network config: %w", err))
	}

	if !resp.Success {
		w.logger.ErrorContext(ctx, "network config application failed",
			"vm_id", vm.ID,
			"error_message", resp.Error.GetMessage(),
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return fmt.Errorf("network config failed: %s", resp.Error.GetMessage())
	}

	latency := time.Since(startTime)
	if w.metrics != nil {
		w.metrics.RecordJobProcessed("network_config", latency)
	}

	w.logger.InfoContext(ctx, "network configuration completed successfully",
		"job_id", jobID,
		"vm_id", vm.ID,
		"config_type", job.Args.ConfigType,
		"latency_ms", latency.Milliseconds(),
	)

	return nil
}

// SnapshotWorker handles VM snapshot operations
// Queue: critical (20 workers)
type SnapshotWorker struct {
	river.WorkerDefaults[SnapshotJob]
	logger      *slog.Logger
	jobManager  *JobManager
	agentClient *AgentClient
	metrics     *MetricsCollector
}

// NewSnapshotWorker creates a new snapshot worker
func NewSnapshotWorker(logger *slog.Logger) *SnapshotWorker {
	w := &SnapshotWorker{
		logger: logger,
	}

	if globalWorkerContext != nil {
		w.jobManager = NewJobManager(globalWorkerContext.DB)
		w.agentClient = globalWorkerContext.AgentClient
		w.metrics = globalWorkerContext.Metrics
	}

	return w
}

// Timeout gives a revert the time a disk restore gets: rolling disks on Ceph
// RBD back to a snapshot takes as long as the disks are large, and the node
// carries it to its end whether or not the panel still waits. Other
// operations keep the queue's default (0).
func (w *SnapshotWorker) Timeout(job *river.Job[SnapshotJob]) time.Duration {
	if job.Args.Operation == SnapshotOpRestore {
		return 8 * time.Hour
	}
	return 0
}

// Work runs a snapshot operation. A snapshot whose taking failed for good is
// marked failed: left pending, it would read as still being taken and refuse
// every later snapshot of the VM.
func (w *SnapshotWorker) Work(ctx context.Context, job *river.Job[SnapshotJob]) error {
	err := w.run(ctx, job)
	if job.Args.Operation == SnapshotOpRestore {
		noteRestore(ctx, job.JobRow, job.Args.VMID, map[string]any{"snapshot": job.Args.Name}, err)
	}
	if job.Args.Operation == SnapshotOpCreate && job.Args.SnapshotID != "" && tryFailed(ctx.Err(), err) &&
		(isJobCancel(err) || lastTry(job.JobRow)) && globalWorkerContext != nil && globalWorkerContext.DB != nil {
		if uerr := globalWorkerContext.DB.WithContext(context.WithoutCancel(ctx)).Model(&models.Snapshot{}).
			Where("id = ? AND status = ?", job.Args.SnapshotID, models.SnapshotStatusPending).
			Update("status", models.SnapshotStatusFailed).Error; uerr != nil {
			w.logger.ErrorContext(ctx, "could not mark the snapshot failed", "snapshot_id", job.Args.SnapshotID, "error", uerr)
		}
	}
	return err
}

func (w *SnapshotWorker) run(ctx context.Context, job *river.Job[SnapshotJob]) error {
	startTime := time.Now()
	jobID := fmt.Sprintf("%d", job.ID)

	w.logger.InfoContext(ctx, "processing snapshot operation",
		"job_id", jobID,
		"vm_id", job.Args.VMID,
		"snapshot_id", job.Args.SnapshotID,
		"operation", job.Args.Operation,
		"node_id", job.Args.NodeID,
		"attempt", job.Attempt,
	)

	// Validate operation type
	if err := ValidateSnapshotOperation(job.Args.Operation); err != nil {
		w.logger.ErrorContext(ctx, "invalid snapshot operation",
			"error", err,
			"operation", job.Args.Operation,
		)
		return river.JobCancel(fmt.Errorf("invalid operation: %w", err))
	}

	// Get dependencies
	if globalWorkerContext == nil {
		return fmt.Errorf("worker context not initialized")
	}

	vmRepo := globalWorkerContext.VMRepo
	nodeRepo := globalWorkerContext.NodeRepo

	// Get VM details
	vm, err := vmRepo.GetByID(ctx, job.Args.VMID)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get VM",
			"error", err,
			"vm_id", job.Args.VMID,
		)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return river.JobCancel(fmt.Errorf("the VM no longer exists: %w", err))
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}

	// A snapshot taken or removed while a restore replaces the disks would be
	// in the wrong ones; the restore itself is the job that holds them.
	if MigrationActive(ctx, vm.ID) || (job.Args.Operation != SnapshotOpRestore && RestoreActive(ctx, globalWorkerContext.DB, vm.ID)) {
		return river.JobSnooze(30 * time.Second)
	}
	// Get node details
	node, err := nodeRepo.GetByID(ctx, currentNode(vm, job.Args.NodeID))
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get node",
			"error", err,
			"node_id", job.Args.NodeID,
		)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return river.JobCancel(fmt.Errorf("the VM's node no longer exists: %w", err))
		}
		return fmt.Errorf("failed to get node: %w", err)
	}

	if node.Status != models.NodeStatusActive {
		return fmt.Errorf("node %s is not active (status: %s)", node.ID, node.Status)
	}

	// Get gRPC client for node
	client, err := w.agentClient.GetClient(node.ID, node.IPAddress)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to get agent client",
			"error", err,
			"node_address", node.IPAddress,
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return err
	}

	// Map operation type to gRPC command
	var operation pb.SnapshotOperationType
	var snapshotID string
	switch job.Args.Operation {
	case SnapshotOpCreate:
		operation = pb.SnapshotOperationType_SNAPSHOT_OPERATION_TYPE_CREATE
		snapshotID = job.Args.SnapshotID
	case SnapshotOpRestore:
		operation = pb.SnapshotOperationType_SNAPSHOT_OPERATION_TYPE_RESTORE
		// The agent looks up the libvirt snapshot by SnapshotId, but libvirt
		// created it under the user-given Name — so send the Name (fall back to
		// the DB id only if Name is missing on an older job).
		snapshotID = job.Args.Name
		if snapshotID == "" {
			snapshotID = job.Args.SnapshotID
		}
	case SnapshotOpDelete:
		operation = pb.SnapshotOperationType_SNAPSHOT_OPERATION_TYPE_DELETE
		snapshotID = job.Args.Name
		if snapshotID == "" {
			snapshotID = job.Args.SnapshotID
		}
	default:
		return fmt.Errorf("unsupported snapshot operation: %s", job.Args.Operation)
	}
	if job.Args.Operation == SnapshotOpDelete {
		// Also when the node refuses: the usual refusal is a snapshot that an
		// earlier delete already took with it, and its siblings are gone too.
		defer w.reconcileSnapshots(ctx, client, node, vm.ID)
	}

	// Execute snapshot command via gRPC
	req := &pb.SnapshotRequest{
		VmId:        vm.ID,
		Operation:   operation,
		SnapshotId:  snapshotID,
		Name:        job.Args.Name,
		Description: fmt.Sprintf("Snapshot operation %s for VM %s", job.Args.Operation, vm.ID),
		Quiesce:     job.Args.Quiesce,
		DiskOnly:    job.Args.DiskOnly,
	}

	resp, err := client.CreateSnapshot(agentAuthContext(ctx, node), req)
	if err != nil {
		w.logger.ErrorContext(ctx, "failed to execute snapshot command",
			"error", err,
			"vm_id", vm.ID,
			"operation", operation,
		)

		if IsRetryableError(err) {
			if w.metrics != nil {
				w.metrics.RecordJobRetried()
			}
			return fmt.Errorf("retryable error executing snapshot command: %w", err)
		}

		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return river.JobCancel(fmt.Errorf("non-retryable error executing snapshot command: %w", err))
	}

	if !resp.Success {
		w.logger.ErrorContext(ctx, "snapshot command failed",
			"vm_id", vm.ID,
			"operation", operation,
			"error_code", resp.Error.GetCode(),
			"error_message", resp.Error.GetMessage(),
		)
		if w.metrics != nil {
			w.metrics.RecordJobFailed()
		}
		return fmt.Errorf("snapshot command failed: %s", resp.Error.GetMessage())
	}

	// Update VM status based on operation
	var newStatus models.VMStatus
	switch job.Args.Operation {
	case SnapshotOpRestore:
		newStatus = restoredStatus(resp.GetSnapshot().GetVmState())
		if err := vmRepo.UpdateStatus(ctx, vm.ID, newStatus); err != nil {
			w.logger.ErrorContext(ctx, "failed to update VM status after restore",
				"error", err,
				"vm_id", vm.ID,
			)
		}
		// The node drops its checkpoints on a revert only as far as it can.
		resetBackupChain(ctx, vm.ID)
	}

	// Persist snapshot lifecycle state. The row is created 'pending' and nothing
	// else moves it — without this, every snapshot stays pending forever and
	// restore (which requires 'complete') can never run.
	if globalWorkerContext.DB != nil && job.Args.SnapshotID != "" {
		switch job.Args.Operation {
		case SnapshotOpCreate:
			if err := globalWorkerContext.DB.WithContext(ctx).
				Model(&models.Snapshot{}).Where("id = ?", job.Args.SnapshotID).
				Update("status", models.SnapshotStatusComplete).Error; err != nil {
				w.logger.ErrorContext(ctx, "failed to mark snapshot complete", "error", err, "snapshot_id", job.Args.SnapshotID)
			}
		}
	}
	latency := time.Since(startTime)
	if w.metrics != nil {
		w.metrics.RecordJobProcessed("snapshot_operation", latency)
	}

	w.logger.InfoContext(ctx, "snapshot operation completed successfully",
		"job_id", jobID,
		"vm_id", vm.ID,
		"snapshot_id", snapshotID,
		"operation", job.Args.Operation,
		"latency_ms", latency.Milliseconds(),
	)

	return nil
}

// restoredStatus is the status a VM has after a revert, as its node reports
// it. An agent too old to say always started the VM again.
func restoredStatus(state pb.VMState) models.VMStatus {
	switch state {
	case pb.VMState_VM_STATE_STOPPED:
		return models.VMStatusStopped
	case pb.VMState_VM_STATE_PAUSED:
		return models.VMStatusSuspended
	}
	return models.VMStatusRunning
}

// AuditWorker handles audit log insertion to database
// Queue: audit (20 workers)
type AuditWorker struct {
	river.WorkerDefaults[AuditJob]
	logger    *slog.Logger
	auditRepo *repository.AuditRepository
}

// NewAuditWorker creates a new audit worker with repository
func NewAuditWorker(logger *slog.Logger, auditRepo *repository.AuditRepository) *AuditWorker {
	return &AuditWorker{
		logger:    logger,
		auditRepo: auditRepo,
	}
}

// Work implements the audit job handler - inserts audit log to database
func (w *AuditWorker) Work(ctx context.Context, job *river.Job[AuditJob]) error {
	w.logger.DebugContext(ctx, "processing audit log",
		"action", job.Args.Action,
		"resource_type", job.Args.ResourceType,
		"user_id", job.Args.UserID,
	)

	// Create audit log model from job args
	auditLog := &models.AuditLog{
		UserID:         job.Args.UserID,
		Action:         job.Args.Action,
		ResourceType:   job.Args.ResourceType,
		ResourceID:     job.Args.ResourceID,
		IPAddress:      job.Args.IPAddress,
		UserAgent:      job.Args.UserAgent,
		Details:        job.Args.Details,
		BeforeSnapshot: job.Args.BeforeSnapshot,
		AfterSnapshot:  job.Args.AfterSnapshot,
	}

	// Set timestamp from job if provided, otherwise use current time
	if !job.Args.Timestamp.IsZero() {
		auditLog.CreatedAt = job.Args.Timestamp
	}

	// Insert audit log to database
	// Errors are logged but not returned to prevent job retries for audit logs
	if err := w.auditRepo.Create(ctx, auditLog); err != nil {
		w.logger.ErrorContext(ctx, "failed to insert audit log",
			"error", err,
			"action", job.Args.Action,
			"resource_type", job.Args.ResourceType,
		)
		// Return nil to prevent retries - audit log failures should not block the system
		return nil
	}

	w.logger.DebugContext(ctx, "audit log inserted successfully",
		"audit_id", auditLog.ID,
		"action", job.Args.Action,
	)

	return nil
}

// detachFloatingIPsOnNode removes the host-side rules of every floating IP
// attached to a VM that has just been destroyed.
//
// This lives here rather than only in VMService because, with the job queue
// enabled (i.e. in production), DeleteVM merely enqueues and it is this worker —
// not the service — that performs the cleanup. Doing it in the service alone
// meant the rules were never torn down on a real delete.
//
// Ordering matters: it must run BEFORE the VM's own address is released back to
// the pool, otherwise a stale DNAT keeps pointing at an address that has been
// handed to a different tenant's VM.
//
// Best-effort: an unreachable node leaves rules behind, which the panel's
// floating IP reconciler and the next attach both overwrite.
func (w *VMOperationWorker) detachFloatingIPsOnNode(ctx context.Context, client pb.NodeAgentClient, node *models.Node, vmID string) {
	if client == nil || globalWorkerContext == nil || globalWorkerContext.DB == nil {
		return
	}
	var addrs []models.IPAddress
	if err := globalWorkerContext.DB.WithContext(ctx).
		Where("vm_id = ? AND delivery_mode = ?", vmID, models.IPDeliveryFloating).
		Find(&addrs).Error; err != nil || len(addrs) == 0 {
		return
	}
	for i := range addrs {
		bridge := ""
		if globalWorkerContext.IPAMRepo != nil {
			if pool, err := globalWorkerContext.IPAMRepo.GetPool(ctx, addrs[i].PoolID); err == nil && pool != nil {
				bridge = pool.Bridge
			}
		}
		if _, err := client.ConfigureFloatingIP(agentAuthContext(ctx, node), &pb.FloatingIPRequest{
			FloatingIp: addrs[i].Address,
			VmId:       vmID,
			Bridge:     bridge,
			Attach:     false,
		}); err != nil {
			w.logger.WarnContext(ctx, "failed to detach floating IP on node during VM delete",
				"vm_id", vmID, "address", addrs[i].Address, "error", err)
		} else {
			w.logger.InfoContext(ctx, "floating IP detached on node during VM delete",
				"vm_id", vmID, "address", addrs[i].Address)
		}
	}
}
