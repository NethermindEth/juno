package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/NethermindEth/juno/blockchain/networks"
	_ "github.com/NethermindEth/juno/jemalloc"
	"github.com/NethermindEth/juno/l1/eth"
	"github.com/NethermindEth/juno/node"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/sync/rpcsource"
	"github.com/NethermindEth/juno/utils"
	_ "github.com/NethermindEth/juno/utils/cbor/registry"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/juno/vm"
	"github.com/mitchellh/mapstructure"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/automaxprocs/maxprocs"
)

const greeting = `
       _
      | |
      | |_   _ _ __   ___
  _   | | | | | '_ \ / _ \
 | |__| | |_| | | | | (_) |
  \____/ \__,_|_| |_|\___/ %s

Juno is a Go implementation of a Starknet full-node client created by Nethermind.

`

const (
	configF                             = "config"
	logLevelF                           = "log-level"
	logJSONF                            = "log-json"
	httpF                               = "http"
	httpHostF                           = "http-host"
	httpPortF                           = "http-port"
	wsF                                 = "ws"
	wsHostF                             = "ws-host"
	wsPortF                             = "ws-port"
	dbPathF                             = "db-path"
	networkF                            = "network"
	ethNodeF                            = "eth-node"
	disableL1VerificationF              = "disable-l1-verification"
	useNewL1ClientF                     = "use-new-l1-client"
	pprofF                              = "pprof"
	pprofHostF                          = "pprof-host"
	pprofPortF                          = "pprof-port"
	colourF                             = "colour"
	preConfirmedPollIntervalF           = "preconfirmed-poll-interval"
	preConfirmedStaleAfterF             = "preconfirmed-stale-after"
	preConfirmedOnDemandWaitF           = "preconfirmed-on-demand-wait"
	disableSyncF                        = "disable-sync"
	syncStopAtBlockF                    = "sync-stop-at-block"
	rpcSyncURLF                         = "rpc-sync-url"
	rpcSyncModeF                        = "rpc-sync-mode"
	p2pF                                = "p2p"
	p2pAddrF                            = "p2p-addr"
	p2pPublicAddrF                      = "p2p-public-addr"
	p2pPeersF                           = "p2p-peers"
	p2pFeederNodeF                      = "p2p-feeder-node"
	p2pPrivateKey                       = "p2p-private-key"
	metricsF                            = "metrics"
	metricsHostF                        = "metrics-host"
	metricsPortF                        = "metrics-port"
	grpcF                               = "grpc"
	grpcHostF                           = "grpc-host"
	grpcPortF                           = "grpc-port"
	maxVMsF                             = "max-vms"
	maxVMQueueF                         = "max-vm-queue"
	remoteDBF                           = "remote-db"
	rpcMaxBlockScanF                    = "rpc-max-block-scan"
	dbCacheSizeF                        = "db-cache-size"
	dbMaxHandlesF                       = "db-max-handles"
	gwAPIKeyF                           = "gw-api-key" //nolint: gosec
	gwTimeoutsF                         = "gw-timeouts"
	cnNameF                             = "cn-name"
	cnFeederURLF                        = "cn-feeder-url"
	cnGatewayURLF                       = "cn-gateway-url"
	cnL1ChainIDF                        = "cn-l1-chain-id"
	cnL2ChainIDF                        = "cn-l2-chain-id"
	cnCoreContractAddressF              = "cn-core-contract-address"
	cnUnverifiableRangeF                = "cn-unverifiable-range"
	callMaxStepsF                       = "rpc-call-max-steps"
	callMaxGasF                         = "rpc-call-max-gas"
	corsEnableF                         = "rpc-cors-enable"
	versionedConstantsFileF             = "versioned-constants-file"
	pluginPathF                         = "plugin-path"
	seqEnF                              = "seq-enable"
	seqBlockTimeF                       = "seq-block-time"
	seqGenesisFileF                     = "seq-genesis-file"
	seqDisableFeesF                     = "seq-disable-fees"
	readinessBlockToleranceF            = "readiness-block-tolerance"
	httpUpdateHostF                     = "http-update-host"
	httpUpdatePortF                     = "http-update-port"
	submittedTransactionsCacheSizeF     = "submitted-transactions-cache-size"
	submittedTransactionsCacheEntryTTLF = "submitted-transactions-cache-entry-ttl"
	disableRPCBatchRequestsF            = "disable-rpc-batch-requests"
	dbCompactionConcurrencyF            = "db-compaction-concurrency"
	dbMemtableSizeF                     = "db-memtable-size"
	dbMemtableCountF                    = "db-memtable-count"
	dbFastDecoderF                      = "db-fast-decoder"
	dbCompressionF                      = "db-compression"
	rpcRequestTimeoutF                  = "rpc-request-timeout"
	rpcMaxConcurrentRequestsF           = "rpc-max-concurrent-requests"
	rpcMaxRequestQueueF                 = "rpc-max-request-queue"
	rpcMaxWSConnectionsF                = "rpc-max-ws-connections"
	rpcMaxSubscriptionsF                = "rpc-max-subscriptions"
	rpcMaxSubscriptionsMemoryF          = "rpc-max-subscriptions-memory"
	rpcMaxBatchSizeF                    = "rpc-max-batch-size"
	rpcMaxBatchResponseSizeF            = "rpc-max-batch-response-size"
	rpcBatchConcurrencyF                = "rpc-batch-concurrency"
	maxConcurrentCompilationsF          = "max-concurrent-compilations"
	maxCompilationQueueF                = "max-compilation-queue"
	maxCompilationMemoryF               = "max-compilation-memory"
	nodeMemoryReserveF                  = "node-memory-reserve"
	maxCompilationCPUTimeF              = "max-compilation-cpu-time"
	disableReceivedTxnStreamF           = "disable-received-txn-stream"
	newStateF                           = "new-state"
	useBroadcastF                       = "use-broadcast"
	pruneModeF                          = node.PruneModeFlag
	pruneMinAgeF                        = node.PruneMinAgeFlag

	defaultConfig                             = ""
	defaultLogJSON                            = false
	defaultHost                               = "localhost"
	defaultHTTP                               = false
	defaultHTTPPort                           = 6060
	defaultWS                                 = false
	defaultWSPort                             = 6061
	defaultEthNode                            = ""
	defaultDisableL1Verification              = false
	defaultUseNewL1Client                     = false
	defaultPprof                              = false
	defaultPprofPort                          = 6062
	defaultColour                             = true
	defaultPreConfirmedPollInterval           = preconfirmed.DefaultPollInterval
	defaultPreConfirmedStaleAfter             = preconfirmed.DefaultStaleAfter
	defaultPreConfirmedOnDemandWait           = preconfirmed.DefaultOnDemandWait
	defaultDisableSync                        = false
	defaultSyncStopAtBlock                    = 0
	defaultRPCSyncURL                         = ""
	defaultP2p                                = false
	defaultP2pAddr                            = ""
	defaultP2pPublicAddr                      = ""
	defaultP2pPeers                           = ""
	defaultP2pFeederNode                      = false
	defaultP2pPrivateKey                      = ""
	defaultMetrics                            = false
	defaultMetricsPort                        = 9090
	defaultGRPC                               = false
	defaultGRPCPort                           = 6064
	defaultRemoteDB                           = ""
	defaultRPCMaxBlockScan                    = math.MaxUint
	defaultCacheSizeMb                        = 1024
	defaultDBMaxHandlesFloor                  = 1024
	defaultDBMaxHandlesCeiling                = 1_048_576
	defaultGwAPIKey                           = ""
	defaultCNName                             = ""
	defaultCNFeederURL                        = ""
	defaultCNGatewayURL                       = ""
	defaultCNL1ChainID                        = ""
	defaultCNL2ChainID                        = ""
	defaultCNCoreContractAddressStr           = ""
	defaultCallMaxSteps                       = vm.DefaultMaxSteps
	defaultCallMaxGas                         = vm.DefaultMaxGas
	defaultGwTimeout                          = "5s"
	defaultCorsEnable                         = false
	defaultVersionedConstantsFile             = ""
	defaultPluginPath                         = ""
	defaultSeqEn                              = false
	defaultSeqBlockTime                       = 60
	defaultSeqGenesisFile                     = ""
	defaultSeqDisableFees                     = false
	defaultReadinessBlockTolerance            = 6
	defaultHTTPUpdatePort                     = 0
	defaultSubmittedTransactionsCacheSize     = 10_000
	defaultSubmittedTransactionsCacheEntryTTL = 5 * time.Minute
	defaultNewState                           = false
	defaultUseBroadcast                       = false
	defaultDisableRPCBatchRequests            = false
	defaultDBCompactionConcurrency            = ""
	defaultDBMemtableSize                     = 256
	defaultDBMemtableCount                    = 2
	defaultDBFastDecoder                      = false
	defaultDBCompression                      = "zstd"
	defaultRPCRequestTimeout                  = 1 * time.Minute
	defaultRPCMaxConcurrentRequests           = 1024
	defaultRPCMaxQueuedRequests               = 2048
	defaultRPCMaxWSConnections                = 0
	defaultRPCMaxSubscriptions                = 0
	defaultRPCMaxSubscriptionsMemory          = 0
	defaultRPCMaxBatchSize                    = 1000
	defaultRPCMaxBatchResponseSize            = 64 // MB
	defaultRPCBatchConcurrency                = uint(0)
	defaultMaxConcurrentCompilations          = uint64(0)
	defaultMaxCompilationQueue                = uint64(0)
	defaultMaxCompilationMemory               = 4 * 1024 // MB (4 GB) per compilation process
	defaultNodeMemoryReserve                  = 4 * 1024 // MB (4 GB) reserved for the rest of the node
	defaultMaxCompilationCPUTime              = 10       // seconds of CPU time per compilation process
	defaultDisableReceivedTxnStream           = false
	defaultPruneMode                          = uint64(0)
	defaultPruneMinAge                        = 1 * time.Hour

	configFlagUsage                       = "The YAML configuration file."
	logLevelFlagUsage                     = "Options: trace, debug, info, warn, error."
	logJSONUsage                          = "Use JSON encoding for log output."
	httpUsage                             = "Enables the HTTP RPC server on the default port and interface."
	httpHostUsage                         = "The interface on which the HTTP RPC server will listen for requests."
	httpPortUsage                         = "The port on which the HTTP server will listen for requests."
	wsUsage                               = "Enables the WebSocket RPC server on the default port."
	wsHostUsage                           = "The interface on which the WebSocket RPC server will listen for requests."
	wsPortUsage                           = "The port on which the WebSocket server will listen for requests."
	dbPathUsage                           = "Location of the database files."
	networkUsage                          = "Options: mainnet, sepolia, sepolia-integration."
	networkCustomName                     = "Custom network name."
	networkCustomFeederUsage              = "Custom network feeder URL."
	networkCustomGatewayUsage             = "Custom network gateway URL."
	networkCustomL1ChainIDUsage           = "Custom network L1 chain id."
	networkCustomL2ChainIDUsage           = "Custom network L2 chain id."
	networkCustomCoreContractAddressUsage = "Custom network core contract address."
	networkCustomUnverifiableRange        = "Custom network range of blocks to skip hash verifications (e.g. `0,100`)."
	pprofUsage                            = "Enables the pprof endpoint on the default port."
	pprofHostUsage                        = "The interface on which the pprof HTTP server will listen for requests."
	pprofPortUsage                        = "The port on which the pprof HTTP server will listen for requests."
	colourUsage                           = "Use `--colour=false` command to disable colourized outputs (ANSI Escape Codes)."
	ethNodeUsage                          = "WebSocket endpoint of the Ethereum node. To verify the correctness of the L2 chain, " +
		"Juno must connect to an Ethereum node and parse events in the Starknet contract."
	disableL1VerificationUsage = "Disables L1 verification since an Ethereum node is not provided."
	useNewL1ClientUsage        = "Use the experimental L1 client implementation. " +
		"Requires --eth-node."
	preConfirmedPollIntervalUsage = "Sets how frequently pre_confirmed block will be updated" +
		"(0s will disable fetching of pre_confirmed block)."
	preConfirmedStaleAfterUsage = "How long after a pre_confirmed poll its result is served " +
		"as is. Once stale, an RPC request reading the pre_confirmed block triggers a new poll " +
		"first (0s: every request polls)."
	preConfirmedOnDemandWaitUsage = "Maximum time an RPC request waits for the pre_confirmed " +
		"poll it triggered before answering with the pre_confirmed block already stored " +
		"(0s: never waits)."
	disableSyncUsage     = "Disables L2 synchronization."
	syncStopAtBlockUsage = "Stops Juno once this block is stored. 0 syncs forever."
	rpcSyncURLUsage      = "Starknet JSON-RPC v0.10 endpoint (http, https, ws or wss) " +
		"to sync committed blocks from instead of the feeder gateway. " +
		"Pre-confirmed data still comes from the feeder gateway."
	rpcSyncModeUsage = "How committed-block sync uses --rpc-sync-url. " +
		"follow: every block from the RPC node. " +
		"catch-up: from the RPC node until this node holds every block it has, " +
		"then from the feeder gateway for the rest of the run. " +
		"Options: follow, catch-up."
	p2pUsage           = "EXPERIMENTAL: Enables p2p server."
	p2pAddrUsage       = "EXPERIMENTAL: Specify p2p listening source address as multiaddr.  Example: /ip4/0.0.0.0/tcp/7777"
	p2pPublicAddrUsage = "EXPERIMENTAL: Specify p2p public address as multiaddr.  Example: /ip4/35.243.XXX.XXX/tcp/7777"
	p2pPeersUsage      = "EXPERIMENTAL: Specify list of p2p peers split by a comma. " +
		"These peers can be either Feeder or regular nodes."
	p2pFeederNodeUsage = "EXPERIMENTAL: Run juno as a feeder node which will only sync from feeder gateway and gossip the new" +
		" blocks to the network."
	p2pPrivateKeyUsage   = "EXPERIMENTAL: Hexadecimal representation of a private key on the Ed25519 elliptic curve."
	metricsUsage         = "Enables the Prometheus metrics endpoint on the default port."
	metricsHostUsage     = "The interface on which the Prometheus endpoint will listen for requests."
	metricsPortUsage     = "The port on which the Prometheus endpoint will listen for requests."
	grpcUsage            = "Enable the HTTP gRPC server on the default port."
	grpcHostUsage        = "The interface on which the gRPC server will listen for requests."
	grpcPortUsage        = "The port on which the gRPC server will listen for requests."
	maxVMsUsage          = "Maximum number for VM instances to be used for RPC calls concurrently"
	maxVMQueueUsage      = "Maximum number for requests to queue after reaching max-vms before starting to reject incoming requests"
	remoteDBUsage        = "gRPC URL of a remote Juno node"
	rpcMaxBlockScanUsage = "Maximum number of blocks scanned in single starknet_getEvents call"
	dbCacheSizeUsage     = "Determines the amount of memory (in megabytes) allocated for caching data in the database."
	dbMaxHandlesUsage    = "A soft limit on the number of open files that can be used by the DB. " +
		"When not set, defaults to half of the process fd limit (min 1024, max 1048576)"
	//nolint: gosec // usage text, not a credential
	gwAPIKeyUsage   = "API key for gateway endpoints to avoid throttling"
	gwTimeoutsUsage = "Timeouts for requests made to the gateway. Can be specified in three ways:\n" +
		"- Single value (e.g. '5s'): After each failure, the timeout will increase dynamically.\n" +
		"- Comma-separated list (e.g. '5s,10s,20s'): Each value will be used in sequence after failures.\n" +
		"- Single value with trailing comma (e.g. '5s,'): Uses a fixed timeout without dynamic adjustment."

	callMaxStepsUsage = "Maximum number of steps to be executed in starknet_call requests"
	callMaxGasUsage   = "Maximum number of Sierra gas to be executed in starknet_call requests"

	corsEnableUsage                    = "Enable CORS on RPC endpoints"
	versionedConstantsFileUsage        = "Use custom versioned constants from provided file"
	pluginPathUsage                    = "Path to the plugin .so file"
	seqEnUsage                         = "EXPERIMENTAL: Enables sequencer mode of operation"
	seqBlockTimeUsage                  = "EXPERIMENTAL: Time to build a block, in seconds"
	seqGenesisFileUsage                = "EXPERIMENTAL: Path to the genesis file"
	seqDisableFeesUsage                = "EXPERIMENTAL: Skip charging fees for sequencer execution"
	readinessBlockToleranceUsage       = "Maximum blocks behind latest for /ready endpoints to return 200 OK"
	httpUpdateHostUsage                = "The interface on which the log level and gateway timeouts HTTP server will listen for requests."
	httpUpdatePortUsage                = "The port on which the log level and gateway timeouts HTTP server will listen for requests."
	submittedTransactionsCacheSize     = "Maximum number of entries in the submitted transactions cache"
	submittedTransactionsCacheEntryTTL = "Time-to-live for each entry in the submitted transactions cache"
	disableRPCBatchRequestsUsage       = "Disables handling of batched RPC requests."
	dbCompactionConcurrencyUsage       = "DB compaction concurrency range. " +
		"Format: N (lower=1, upper=N) or M,N (lower=M, upper=N). Default: 1,GOMAXPROCS/2"
	dbMemtableSizeUsage  = "Determines the amount of memory (in MBs) allocated for database memtables."
	dbMemtableCountUsage = "Determines the number of memtables the database can " +
		"queue before stalling writes."
	dbFastDecoderUsage = "Use an experimental, faster decoder when reading data from the database."
	dbCompressionUsage = "Database compression profile. Options: zstd, snappy, minlz. " +
		"Use zstd for low storage."
	rpcRequestTimeoutUsage        = "Maximum time for an RPC request to complete."
	rpcMaxConcurrentRequestsUsage = "Maximum concurrent RPC requests, over HTTP and websocket " +
		"together; 0 disables the limit."
	rpcMaxRequestQueueUsage = "Maximum number of HTTP RPC requests to queue after " +
		"reaching rpc-max-concurrent-requests limit. Websocket requests are never queued."
	rpcMaxWSConnectionsUsage = "Maximum concurrent websocket connections, across all " +
		"RPC versions. 0 (default) disables the limit."
	rpcMaxSubscriptionsUsage = "Maximum subscriptions one websocket connection may hold. " +
		"The limit is per connection so that one client cannot take the slots another needs; " +
		"multiplied by rpc-max-ws-connections it is the most the process will carry. " +
		"0 (default) disables the limit."
	rpcMaxSubscriptionsMemoryUsage = "Maximum memory (in MB) that all websocket subscriptions " +
		"may use together, across all connections. Once reached, new subscriptions are rejected " +
		"until existing ones are closed. Usage is an estimate based on each subscription's " +
		"filters (addresses and keys), not measured memory. 0 (default) disables the limit."
	rpcMaxBatchSizeUsage = "Maximum number of calls in a single batch request. " +
		"0 disables the limit."
	rpcMaxBatchResponseSizeUsage = "Size (in MBs) at which a batch stops being processed. " +
		"The calls answered so far are returned, the rest are not executed. " +
		"0 disables the limit."
	rpcBatchConcurrencyUsage = "Maximum batch calls that run at the same time. " +
		"Every batch request shares this limit, across all RPC versions. " +
		"Default is set based on available hardware resources."
	maxConcurrentCompilationsUsage = "Maximum concurrent Sierra compilations. " +
		"Default is set based on available hardware resources."
	maxCompilationQueueUsage = "Maximum number of compilation requests to queue after " +
		"reaching max-concurrent-compilations. Default sets the queue to twice the concurrency limit."
	maxCompilationMemoryUsage = "Maximum virtual memory (in MB) a Sierra compilation process may " +
		"use; a compilation exceeding it is aborted. Enforced on Linux only. 0 disables the limit."
	maxCompilationCPUTimeUsage = "Maximum CPU time (in seconds) each Sierra compilation process " +
		"may consume; a compilation exceeding it is aborted. Enforced on Linux only. " +
		"0 disables the limit."
	maxCompilationReserveMemory = "Memory (in MB) excluded from the compilations memory budget when " +
		"calculating the default for `max-concurrent-compilations`"
	pruneModeUsage = "Enables block-data and state-history pruning. Pruning is " +
		"disabled by default; passing this flag (with or without a value) turns " +
		"it on. The value is the size of the retention window in blocks, counted " +
		"back from the retention pivot (the lower of the L1-verified head and " +
		"the local L2 head):\n" +
		"  --prune-mode      same as --prune-mode=128; keep 128 blocks below the pivot\n" +
		"  --prune-mode=N    keep blocks in [pivot - N, l2_head], prune below\n" +
		"Blocks at or above the L2 head are always kept. The pivot is at or " +
		"below the L1-verified head, so pruned blocks are reorg-safe. RPC " +
		"remains fully functional for any block inside the retention window; " +
		"requests targeting blocks below the floor fail because their data has " +
		"been deleted. Pruning is irreversible: data deleted under a small " +
		"window cannot be recovered without re-syncing. Changing this value " +
		"across restarts is safe: the window grows or shrinks accordingly. " +
		"Growth is gradual — pruning pauses until the pivot advances enough to " +
		"reach the new floor."
	pruneMinAgeUsage = "Protect blocks whose on-chain timestamp is " +
		"younger than this duration from being pruned. Acts as an " +
		"additional floor on top of --prune-mode: a block is retained " +
		"if either the block-count window or this minimum-age window " +
		"covers it. Set 0 to disable. Default 1h. Requires --prune-mode."
	disableReceivedTxnStreamUsage = "The starknet_subscribeNewTransactions WebSocket API " +
		"allows users to subscribe to new transactions. By default, it streams " +
		"transactions that have been accepted on L2. Users can optionally provide " +
		"a set of finality statuses to be notified about, including transactions " +
		"from canonical blocks, blocks with softer finality guarantees such as " +
		"pre-confirmed, as well as transactions not yet part of " +
		"any block such as received and candidate. When subscribers select the " +
		"RECEIVED status, they will be notified about transactions that have been " +
		"submitted through this node — these transactions are local to the node " +
		"and are not sourced from the network. When this flag is enabled, the " +
		"node will no longer notify subscribers about transactions submitted through it."
	newStateUsage     = "EXPERIMENTAL: Use the new state package implementation."
	useBroadcastUsage = "EXPERIMENTAL: Route event streams through the ring-buffer broadcaster " +
		"instead of feeds"
)

var Version string

func main() {
	if _, err := maxprocs.Set(); err != nil {
		fmt.Printf("error: set maxprocs: %v\n", err)
		return
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	config := new(node.Config)
	cmd := NewCmd(config, func(cmd *cobra.Command, _ []string) error {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), greeting, Version)
		if err != nil {
			return err
		}

		logLevel := log.NewLevel(log.INFO)
		err = logLevel.Set(config.LogLevel)
		if err != nil {
			return err
		}

		n, err := node.New(config, Version, logLevel)
		if err != nil {
			return err
		}

		n.Run(cmd.Context())
		return nil
	})

	if err := cmd.ExecuteContext(ctx); err != nil {
		fmt.Printf("error: %v\n", err)
		cancel()
		//nolint:gocritic // exitAfterDefer: cancel() is called explicitly above before exiting.
		os.Exit(1)
	}
}

// NewCmd returns a command that can be executed with any of the Cobra Execute* functions.
// The RunE field is set to the user-provided run function, allowing for robust testing setups.
//
//  1. NewCmd is called with a non-nil config and a run function.
//  2. An Execute* function is called on the command returned from step 1.
//  3. The config struct is populated.
//  4. Cobra calls the run function.
//
//nolint:funlen,gocyclo // huge function that just sets variables
func NewCmd(config *node.Config, run func(*cobra.Command, []string) error) *cobra.Command {
	junoCmd := &cobra.Command{
		Use:          "juno",
		Short:        "Starknet client implementation in Go.",
		Version:      Version,
		RunE:         run,
		SilenceUsage: true,
	}

	var cfgFile string
	var cwdErr error

	// PreRunE populates the configuration struct from the Cobra flags and Viper configuration.
	// This is called in step 3 of the process described above.
	junoCmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		// If we couldn't find the current working directory and the database path is empty,
		// return the error.
		if cwdErr != nil && config.DatabasePath == "" {
			return fmt.Errorf("find current working directory: %v", cwdErr)
		}

		v := viper.New()
		if cfgFile != "" {
			v.SetConfigType("yaml")
			v.SetConfigFile(cfgFile)
			if err := v.ReadInConfig(); err != nil {
				return err
			}
		}

		v.AutomaticEnv()
		v.SetEnvPrefix("JUNO")
		v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
		if err := v.BindPFlags(cmd.Flags()); err != nil {
			return nil //nolint:nilerr
		}

		// TextUnmarshallerHookFunc allows us to unmarshal values that satisfy the
		// encoding.TextUnmarshaller interface (see the LogLevel type for an example).
		if err := v.Unmarshal(config, viper.DecodeHook(mapstructure.ComposeDecodeHookFunc(
			mapstructure.TextUnmarshallerHookFunc(), mapstructure.StringToTimeDurationHookFunc()))); err != nil {
			return err
		}

		// Pruning is gated on the flag's *presence* (CLI, YAML, or env), not
		// its numeric value — --prune-mode=0 is still "on, retain 0".
		config.Prune = v.IsSet(pruneModeF)

		if config.RPCSyncURL != "" {
			if _, err := parseRPCURL(config.RPCSyncURL); err != nil {
				return fmt.Errorf("invalid --%s %s: %w", rpcSyncURLF, config.RPCSyncURL, err)
			}
		}

		if v.IsSet(rpcSyncModeF) && config.RPCSyncURL == "" {
			return fmt.Errorf("--%s requires --%s to be set", rpcSyncModeF, rpcSyncURLF)
		}

		// Unmarshal decodes a YAML number or bool into the mode without calling UnmarshalText.
		rpcSyncMode := v.GetString(rpcSyncModeF)
		if err := config.RPCSyncMode.Set(rpcSyncMode); err != nil {
			return fmt.Errorf("invalid --%s %s: %w", rpcSyncModeF, rpcSyncMode, err)
		}

		// --prune-min-age layers on top of --prune-mode; without pruning
		// enabled there is no floor for it to constrain.
		if v.IsSet(pruneMinAgeF) && !config.Prune {
			return fmt.Errorf("--%s requires --%s to be set", pruneMinAgeF, pruneModeF)
		}

		// Compilation resource limits are enforced on Linux only. Elsewhere,
		// drop the non-zero defaults to 0 so the compiler doesn't warn about
		// limits it can't apply. A value the user set explicitly (CLI/env/YAML)
		// is preserved, so an intentional limit still triggers the warning.
		if runtime.GOOS != "linux" {
			if !v.IsSet(maxCompilationMemoryF) {
				config.MaxCompilationMemory = 0
			}
			if !v.IsSet(maxCompilationCPUTimeF) {
				config.MaxCompilationCPUTime = 0
			}
		}

		// An absent compilation-sizing flag means "derive at startup";
		// a present one (CLI, env, or YAML) is used as-is, including an explicit 0.
		config.MaxConcurrentCompilationsExplicit = v.IsSet(maxConcurrentCompilationsF)
		config.MaxCompilationQueueExplicit = v.IsSet(maxCompilationQueueF)

		// Set custom network
		if v.IsSet(cnNameF) {
			l1ChainID, ok := new(big.Int).SetString(v.GetString(cnL1ChainIDF), 0)
			if !ok {
				return fmt.Errorf("invalid %s id %s", cnL1ChainIDF, v.GetString(cnL1ChainIDF))
			}
			unverifRange := v.GetIntSlice(cnUnverifiableRangeF)
			if len(unverifRange) != 2 || unverifRange[0] < 0 || unverifRange[1] < 0 {
				return fmt.Errorf("invalid %s:%v, must be uint array of length 2 (e.g. `0,100`)", cnUnverifiableRangeF, unverifRange)
			}

			rawFeederURL := v.GetString(cnFeederURLF)
			rawGatewayURL := v.GetString(cnGatewayURLF)

			feederURL, err := parseHTTPURL(rawFeederURL)
			if err != nil {
				return fmt.Errorf("invalid feeder URL %s: %w", rawFeederURL, err)
			}
			gatewayURL, err := parseHTTPURL(rawGatewayURL)
			if err != nil {
				return fmt.Errorf("invalid gateway URL %s: %w", rawGatewayURL, err)
			}

			config.Network = networks.Network{
				Name:                v.GetString(cnNameF),
				FeederURL:           feederURL,
				GatewayURL:          gatewayURL,
				L1ChainID:           l1ChainID,
				L2ChainID:           v.GetString(cnL2ChainIDF),
				CoreContractAddress: eth.AddressFromString(v.GetString(cnCoreContractAddressF)),
				BlockHashMetaInfo: &networks.BlockHashMetaInfo{
					First07Block:      0,
					UnverifiableRange: []uint64{uint64(unverifRange[0]), uint64(unverifRange[1])},
				},
			}
		}

		return nil
	}

	var defaultDBPath string
	defaultDBPath, cwdErr = os.Getwd()
	// Use empty string if we can't get the working directory.
	// We don't want to return an error here since that would make `--help` fail.
	// If the error is non-nil and a db path is not provided by the user, we'll return it in PreRunE.
	if cwdErr == nil {
		defaultDBPath = filepath.Join(defaultDBPath, "juno")
	}

	// For testing purposes, these variables cannot be declared outside the function because Cobra
	// may mutate their values.
	defaultNetwork := networks.Mainnet
	defaultRPCSyncMode := rpcsource.Follow
	defaultMaxVMs := 3 * runtime.GOMAXPROCS(0)
	defaultCNUnverifiableRange := []int{} // Uint64Slice is not supported in Flags()

	// --- HTTP RPC ---
	junoCmd.Flags().Bool(httpF, defaultHTTP, httpUsage)
	junoCmd.Flags().String(httpHostF, defaultHost, httpHostUsage)
	junoCmd.Flags().Uint16(httpPortF, defaultHTTPPort, httpPortUsage)
	junoCmd.Flags().Bool(corsEnableF, defaultCorsEnable, corsEnableUsage)
	junoCmd.Flags().Uint(rpcMaxBlockScanF, defaultRPCMaxBlockScan, rpcMaxBlockScanUsage)
	junoCmd.Flags().Uint(callMaxStepsF, defaultCallMaxSteps, callMaxStepsUsage)
	junoCmd.Flags().Uint(callMaxGasF, defaultCallMaxGas, callMaxGasUsage)
	junoCmd.Flags().Duration(rpcRequestTimeoutF, defaultRPCRequestTimeout, rpcRequestTimeoutUsage)
	junoCmd.Flags().Uint(
		rpcMaxConcurrentRequestsF,
		defaultRPCMaxConcurrentRequests,
		rpcMaxConcurrentRequestsUsage,
	)
	junoCmd.Flags().Uint(
		rpcMaxRequestQueueF,
		defaultRPCMaxQueuedRequests,
		rpcMaxRequestQueueUsage,
	)
	junoCmd.Flags().Uint(rpcMaxWSConnectionsF, defaultRPCMaxWSConnections, rpcMaxWSConnectionsUsage)
	junoCmd.Flags().Uint(rpcMaxSubscriptionsF, defaultRPCMaxSubscriptions, rpcMaxSubscriptionsUsage)
	junoCmd.Flags().Uint(
		rpcMaxSubscriptionsMemoryF,
		defaultRPCMaxSubscriptionsMemory,
		rpcMaxSubscriptionsMemoryUsage,
	)
	junoCmd.Flags().Uint(rpcMaxBatchSizeF, defaultRPCMaxBatchSize, rpcMaxBatchSizeUsage)
	junoCmd.Flags().Uint(
		rpcMaxBatchResponseSizeF,
		defaultRPCMaxBatchResponseSize,
		rpcMaxBatchResponseSizeUsage,
	)
	junoCmd.Flags().Uint(
		rpcBatchConcurrencyF,
		defaultRPCBatchConcurrency,
		rpcBatchConcurrencyUsage,
	)
	junoCmd.Flags().Bool(
		disableRPCBatchRequestsF, defaultDisableRPCBatchRequests, disableRPCBatchRequestsUsage,
	)
	setCategory(junoCmd, catHTTPRPC,
		httpF,
		httpHostF,
		httpPortF,
		corsEnableF,
		rpcMaxBlockScanF,
		callMaxStepsF,
		callMaxGasF,
		rpcRequestTimeoutF,
		rpcMaxConcurrentRequestsF,
		rpcMaxRequestQueueF,
		rpcMaxWSConnectionsF,
		rpcMaxSubscriptionsF,
		rpcMaxSubscriptionsMemoryF,
		rpcMaxBatchSizeF,
		rpcMaxBatchResponseSizeF,
		rpcBatchConcurrencyF,
		disableRPCBatchRequestsF,
	)

	// --- WebSocket RPC ---
	junoCmd.Flags().Bool(wsF, defaultWS, wsUsage)
	junoCmd.Flags().String(wsHostF, defaultHost, wsHostUsage)
	junoCmd.Flags().Uint16(wsPortF, defaultWSPort, wsPortUsage)
	junoCmd.Flags().Bool(
		disableReceivedTxnStreamF, defaultDisableReceivedTxnStream, disableReceivedTxnStreamUsage,
	)
	setCategory(junoCmd, catWebSocket, wsF, wsHostF, wsPortF, disableReceivedTxnStreamF)

	// --- Network & L1 ---
	junoCmd.Flags().Var(&defaultNetwork, networkF, networkUsage)
	junoCmd.Flags().String(ethNodeF, defaultEthNode, ethNodeUsage)
	junoCmd.Flags().Bool(disableL1VerificationF, defaultDisableL1Verification, disableL1VerificationUsage)
	junoCmd.Flags().Bool(useNewL1ClientF, defaultUseNewL1Client, useNewL1ClientUsage)
	junoCmd.MarkFlagsMutuallyExclusive(ethNodeF, disableL1VerificationF)
	setCategory(junoCmd, catNetwork, networkF, ethNodeF, disableL1VerificationF, useNewL1ClientF)

	// --- Sync & Polling ---
	junoCmd.Flags().Bool(disableSyncF, defaultDisableSync, disableSyncUsage)
	junoCmd.Flags().Uint64(syncStopAtBlockF, defaultSyncStopAtBlock, syncStopAtBlockUsage)
	junoCmd.Flags().Duration(
		preConfirmedPollIntervalF, defaultPreConfirmedPollInterval, preConfirmedPollIntervalUsage,
	)
	junoCmd.Flags().Duration(
		preConfirmedStaleAfterF, defaultPreConfirmedStaleAfter, preConfirmedStaleAfterUsage,
	)
	junoCmd.Flags().Duration(
		preConfirmedOnDemandWaitF, defaultPreConfirmedOnDemandWait, preConfirmedOnDemandWaitUsage,
	)
	junoCmd.Flags().String(remoteDBF, defaultRemoteDB, remoteDBUsage)
	junoCmd.Flags().Uint(
		readinessBlockToleranceF, defaultReadinessBlockTolerance, readinessBlockToleranceUsage,
	)
	junoCmd.Flags().String(rpcSyncURLF, defaultRPCSyncURL, rpcSyncURLUsage)
	junoCmd.Flags().Var(&defaultRPCSyncMode, rpcSyncModeF, rpcSyncModeUsage)
	setCategory(junoCmd, catSyncPolling,
		disableSyncF,
		syncStopAtBlockF,
		preConfirmedPollIntervalF,
		preConfirmedStaleAfterF,
		preConfirmedOnDemandWaitF,
		remoteDBF,
		readinessBlockToleranceF,
		rpcSyncURLF,
		rpcSyncModeF,
	)

	// --- Gateway ---
	junoCmd.Flags().String(gwAPIKeyF, defaultGwAPIKey, gwAPIKeyUsage)
	junoCmd.Flags().String(gwTimeoutsF, defaultGwTimeout, gwTimeoutsUsage)
	setCategory(junoCmd, catGateway, gwAPIKeyF, gwTimeoutsF)

	// --- Pruning ---
	junoCmd.Flags().Uint64(pruneModeF, defaultPruneMode, pruneModeUsage)
	// NoOptDefVal lets users pass --prune-mode without a value (treated as 128).
	junoCmd.Flags().Lookup(pruneModeF).NoOptDefVal = "128"
	junoCmd.Flags().Duration(pruneMinAgeF, defaultPruneMinAge, pruneMinAgeUsage)
	setCategory(junoCmd, catPruning, pruneModeF, pruneMinAgeF)

	// --- Logging ---
	junoCmd.Flags().String(logLevelF, log.INFO.String(), logLevelFlagUsage)
	junoCmd.Flags().Bool(logJSONF, defaultLogJSON, logJSONUsage)
	junoCmd.Flags().Bool(colourF, defaultColour, colourUsage)
	setCategory(junoCmd, catLogging, logLevelF, logJSONF, colourF)

	// --- Logs HTTP Update Endpoint ---
	junoCmd.Flags().String(httpUpdateHostF, defaultHost, httpUpdateHostUsage)
	junoCmd.Flags().Uint16(httpUpdatePortF, defaultHTTPUpdatePort, httpUpdatePortUsage)
	setCategory(junoCmd, catLogsHTTPUpdate, httpUpdateHostF, httpUpdatePortF)

	// --- Metrics ---
	junoCmd.Flags().Bool(metricsF, defaultMetrics, metricsUsage)
	junoCmd.Flags().String(metricsHostF, defaultHost, metricsHostUsage)
	junoCmd.Flags().Uint16(metricsPortF, defaultMetricsPort, metricsPortUsage)
	setCategory(junoCmd, catMetrics,
		metricsF, metricsHostF, metricsPortF,
	)

	// --- Database ---
	junoCmd.Flags().String(dbPathF, defaultDBPath, dbPathUsage)
	junoCmd.Flags().Uint(dbCacheSizeF, defaultCacheSizeMb, dbCacheSizeUsage)
	junoCmd.Flags().Int(dbMaxHandlesF, defaultDBMaxHandles(), dbMaxHandlesUsage)
	junoCmd.Flags().String(
		dbCompactionConcurrencyF, defaultDBCompactionConcurrency, dbCompactionConcurrencyUsage,
	)
	junoCmd.Flags().Uint(dbMemtableSizeF, defaultDBMemtableSize, dbMemtableSizeUsage)
	junoCmd.Flags().Uint(dbMemtableCountF, defaultDBMemtableCount, dbMemtableCountUsage)
	junoCmd.Flags().String(dbCompressionF, defaultDBCompression, dbCompressionUsage)
	junoCmd.Flags().Bool(dbFastDecoderF, defaultDBFastDecoder, dbFastDecoderUsage)
	setCategory(junoCmd, catDatabase,
		dbPathF, dbCacheSizeF, dbMaxHandlesF,
		dbCompactionConcurrencyF, dbMemtableSizeF, dbMemtableCountF, dbCompressionF, dbFastDecoderF,
	)

	// --- Transaction Cache ---
	junoCmd.Flags().Uint(submittedTransactionsCacheSizeF, defaultSubmittedTransactionsCacheSize, submittedTransactionsCacheSize)
	junoCmd.Flags().Duration(
		submittedTransactionsCacheEntryTTLF,
		defaultSubmittedTransactionsCacheEntryTTL,
		submittedTransactionsCacheEntryTTL,
	)
	setCategory(junoCmd, catTxCache,
		submittedTransactionsCacheSizeF, submittedTransactionsCacheEntryTTLF,
	)

	// --- VM & Compilation ---
	junoCmd.Flags().Uint(maxVMsF, uint(defaultMaxVMs), maxVMsUsage)
	junoCmd.Flags().Uint(maxVMQueueF, 2*uint(defaultMaxVMs), maxVMQueueUsage)
	junoCmd.Flags().Uint64(
		maxConcurrentCompilationsF,
		defaultMaxConcurrentCompilations,
		maxConcurrentCompilationsUsage,
	)
	junoCmd.Flags().Uint64(
		maxCompilationQueueF,
		defaultMaxCompilationQueue,
		maxCompilationQueueUsage,
	)
	junoCmd.Flags().Uint(maxCompilationMemoryF, defaultMaxCompilationMemory, maxCompilationMemoryUsage)
	junoCmd.Flags().Uint(
		nodeMemoryReserveF, defaultNodeMemoryReserve, maxCompilationReserveMemory,
	)
	junoCmd.Flags().Uint(
		maxCompilationCPUTimeF, defaultMaxCompilationCPUTime, maxCompilationCPUTimeUsage,
	)
	junoCmd.Flags().String(
		versionedConstantsFileF, defaultVersionedConstantsFile, versionedConstantsFileUsage,
	)
	setCategory(junoCmd, catVMCompile,
		maxVMsF, maxVMQueueF,
		maxConcurrentCompilationsF,
		maxCompilationQueueF,
		maxCompilationMemoryF,
		nodeMemoryReserveF,
		maxCompilationCPUTimeF,
		versionedConstantsFileF,
	)

	// --- Custom Network ---
	junoCmd.Flags().String(cnNameF, defaultCNName, networkCustomName)
	junoCmd.Flags().String(cnFeederURLF, defaultCNFeederURL, networkCustomFeederUsage)
	junoCmd.Flags().String(cnGatewayURLF, defaultCNGatewayURL, networkCustomGatewayUsage)
	junoCmd.Flags().String(cnL1ChainIDF, defaultCNL1ChainID, networkCustomL1ChainIDUsage)
	junoCmd.Flags().String(cnL2ChainIDF, defaultCNL2ChainID, networkCustomL2ChainIDUsage)
	junoCmd.Flags().String(
		cnCoreContractAddressF, defaultCNCoreContractAddressStr, networkCustomCoreContractAddressUsage,
	)
	junoCmd.Flags().IntSlice(
		cnUnverifiableRangeF, defaultCNUnverifiableRange, networkCustomUnverifiableRange,
	)
	junoCmd.MarkFlagsRequiredTogether(
		cnNameF, cnFeederURLF, cnGatewayURLF,
		cnL1ChainIDF, cnL2ChainIDF, cnCoreContractAddressF, cnUnverifiableRangeF,
	)
	junoCmd.MarkFlagsMutuallyExclusive(networkF, cnNameF)
	setCategory(junoCmd, catCustomNetwork,
		cnNameF, cnFeederURLF, cnGatewayURLF,
		cnL1ChainIDF, cnL2ChainIDF, cnCoreContractAddressF, cnUnverifiableRangeF,
	)

	// --- Profiling ---
	junoCmd.Flags().Bool(pprofF, defaultPprof, pprofUsage)
	junoCmd.Flags().String(pprofHostF, defaultHost, pprofHostUsage)
	junoCmd.Flags().Uint16(pprofPortF, defaultPprofPort, pprofPortUsage)
	setCategory(junoCmd, catProfiling,
		pprofF, pprofHostF, pprofPortF,
	)

	// --- P2P (experimental) ---
	junoCmd.Flags().Bool(p2pF, defaultP2p, p2pUsage)
	junoCmd.Flags().String(p2pAddrF, defaultP2pAddr, p2pAddrUsage)
	junoCmd.Flags().String(p2pPublicAddrF, defaultP2pPublicAddr, p2pPublicAddrUsage)
	junoCmd.Flags().String(p2pPeersF, defaultP2pPeers, p2pPeersUsage)
	junoCmd.Flags().Bool(p2pFeederNodeF, defaultP2pFeederNode, p2pFeederNodeUsage)
	junoCmd.Flags().String(p2pPrivateKey, defaultP2pPrivateKey, p2pPrivateKeyUsage)
	junoCmd.MarkFlagsMutuallyExclusive(p2pFeederNodeF, p2pPeersF)
	setCategory(junoCmd, catP2P,
		p2pF, p2pAddrF, p2pPublicAddrF, p2pPeersF, p2pFeederNodeF, p2pPrivateKey,
	)

	// --- Sequencer ---
	junoCmd.Flags().Bool(seqEnF, defaultSeqEn, seqEnUsage)
	junoCmd.Flags().Uint(seqBlockTimeF, defaultSeqBlockTime, seqBlockTimeUsage)
	junoCmd.Flags().String(seqGenesisFileF, defaultSeqGenesisFile, seqGenesisFileUsage)
	junoCmd.Flags().Bool(seqDisableFeesF, defaultSeqDisableFees, seqDisableFeesUsage)
	setCategory(junoCmd, catSequencer, seqEnF, seqBlockTimeF, seqGenesisFileF, seqDisableFeesF)

	// --- gRPC ---
	junoCmd.Flags().Bool(grpcF, defaultGRPC, grpcUsage)
	junoCmd.Flags().String(grpcHostF, defaultHost, grpcHostUsage)
	junoCmd.Flags().Uint16(grpcPortF, defaultGRPCPort, grpcPortUsage)
	setCategory(junoCmd, catGRPC, grpcF, grpcHostF, grpcPortF)

	// --- Plugins & Misc ---
	junoCmd.Flags().StringVar(&cfgFile, configF, defaultConfig, configFlagUsage)
	junoCmd.Flags().String(pluginPathF, defaultPluginPath, pluginPathUsage)
	junoCmd.Flags().Bool(newStateF, defaultNewState, newStateUsage)
	junoCmd.Flags().Bool(useBroadcastF, defaultUseBroadcast, useBroadcastUsage)
	setCategory(junoCmd, catMisc, configF, pluginPathF, newStateF, useBroadcastF)

	junoCmd.SetUsageFunc(writeGroupedUsage)
	junoCmd.AddCommand(GenP2PKeyPair(), DBCmd(defaultDBPath), CompileSierraCmd())

	return junoCmd
}

// defaultDBMaxHandles gives the DB half of the process fd limit, clamped to
// [defaultDBMaxHandlesFloor, defaultDBMaxHandlesCeiling].
func defaultDBMaxHandles() int {
	fdLimit, err := utils.MaxFDLimit()
	if err != nil {
		return defaultDBMaxHandlesFloor
	}
	return dbMaxHandlesForFDLimit(fdLimit)
}

func dbMaxHandlesForFDLimit(fdLimit uint64) int {
	return max(int(min(fdLimit/2, defaultDBMaxHandlesCeiling)), defaultDBMaxHandlesFloor)
}

func parseHTTPURL(rawURL string) (*url.URL, error) {
	return parseURL(rawURL, "http", "https")
}

func parseRPCURL(rawURL string) (*url.URL, error) {
	return parseURL(rawURL, "http", "https", "ws", "wss")
}

func parseURL(rawURL string, allowedSchemes ...string) (*url.URL, error) {
	// rejects relative / scheme-less strings
	u, err := url.ParseRequestURI(rawURL)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(allowedSchemes, u.Scheme) {
		return nil, fmt.Errorf(
			"URL must use one of the %s schemes, got %s", strings.Join(allowedSchemes, ", "), u.Scheme,
		)
	}
	if u.Host == "" {
		return nil, errors.New("URL must have a host")
	}
	return u, nil
}
