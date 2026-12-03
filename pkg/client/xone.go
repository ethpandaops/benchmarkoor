package client

type xoneSpec struct{}

// NewXoneSpec creates a new xone client specification.
func NewXoneSpec() Spec {
	return &xoneSpec{}
}

// Ensure interface compliance.
var _ Spec = (*xoneSpec)(nil)

func (s *xoneSpec) Type() ClientType {
	return ClientXone
}

// DefaultImage returns the published xone image. It is linux/amd64 only.
func (s *xoneSpec) DefaultImage() string {
	return "docker.io/xonesh/xone:latest"
}

func (s *xoneSpec) DefaultCommand() []string {
	return []string{
		// Data directory
		"--datadir=/data",
		// Peering / syncing — disabled for benchmarks
		"--nodiscover",
		"--maxpeers=0",
		"--syncmode=full",
		// "Public" JSON-RPC API
		"--http",
		"--http.addr=0.0.0.0",
		"--http.port=8545",
		"--http.api=eth,net,web3,debug,admin",
		// Engine API. authrpc.addr defaults to 127.0.0.1, must override
		// so the runner can reach it from outside the container.
		"--authrpc.addr=0.0.0.0",
		"--authrpc.port=8551",
		"--authrpc.jwtsecret=/tmp/jwtsecret",
		// Metrics
		"--metrics",
		"--metrics.addr=0.0.0.0",
		"--metrics.port=6060",
	}
}

// GenesisFlag: xone reads a geth-format genesis and initialises an empty
// datadir from it on first start, so no separate init step is needed.
func (s *xoneSpec) GenesisFlag() string {
	return "--override.genesis="
}

func (s *xoneSpec) RequiresInit() bool {
	return false
}

func (s *xoneSpec) InitCommand() []string {
	return nil
}

func (s *xoneSpec) DataDir() string {
	return "/data"
}

func (s *xoneSpec) GenesisPath() string {
	return "/network-config/genesis.json"
}

func (s *xoneSpec) JWTPath() string {
	return "/tmp/jwtsecret"
}

func (s *xoneSpec) RPCPort() int {
	return 8545
}

func (s *xoneSpec) EnginePort() int {
	return 8551
}

func (s *xoneSpec) MetricsPort() int {
	return 6060
}

func (s *xoneSpec) DefaultEnvironment() map[string]string {
	return nil
}

// RPCRollbackSpec returns nil: use a container-level rollback strategy
// (container-recreate or container-checkpoint-restore) until debug_setHead
// rollback is verified with benchmarkoor.
func (s *xoneSpec) RPCRollbackSpec() *RPCRollbackSpec {
	return nil
}

func (s *xoneSpec) DefaultConfigFiles() map[string]string {
	return nil
}

// SnapshotPrepareArgs returns nil; xone needs no snapshot-only args.
func (s *xoneSpec) SnapshotPrepareArgs() []string {
	return nil
}

// DBMaintenanceCommands returns nil; benchmarkoor has no offline
// compaction command for xone yet.
func (s *xoneSpec) DBMaintenanceCommands(_ string) *DBMaintenanceCommands {
	return nil
}
