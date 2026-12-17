package restake

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txauth "github.com/cosmos/cosmos-sdk/x/auth/tx"

	coregrpc "github.com/tessellated-io/fractal/core/grpc"
	"github.com/tessellated-io/fractal/core/log"
	"github.com/tessellated-io/fractal/core/runner"
	"github.com/tessellated-io/fractal/core/traceid"
	"github.com/tessellated-io/healthchecks/health"
	"github.com/tessellated-io/pickaxe/arrays"
	chainregistry "github.com/tessellated-io/pickaxe/cosmos/chain-registry"
	"github.com/tessellated-io/pickaxe/cosmos/rpc"
	"github.com/tessellated-io/pickaxe/cosmos/tx"
	"github.com/tessellated-io/pickaxe/crypto"
	"github.com/tessellated-io/pickaxe/util"
	routertypes "github.com/tessellated-io/router/types"
)

var (
	wg      sync.WaitGroup
	results RestakeResults = []*RestakeResult{}
)

// A restake client runs restake clients based on configurations in the Restake registry.
type RestakeManager struct {
	version string

	// Core services
	cdc            *codec.ProtoCodec
	chainRouter    routertypes.Router
	connectionPool *coregrpc.ConnectionPool
	gasManager     tx.GasManager
	logger         *log.Logger

	// Restake services
	configurationLoader *configurationLoader

	debug_runSync bool
}

var _ runner.Task = (*RestakeManager)(nil)

func NewRestakeManager(
	version string,

	configurationLoader *configurationLoader,
	connectionPool *coregrpc.ConnectionPool,
	logger *log.Logger,

	// NOTE: Chain router is injected from cmd so that we can hot swap if needed.
	chainRouter routertypes.Router,

	// If `true`, run restake synchronously across networks to aid in debugging.
	gasManager tx.GasManager,

	debug_runSync bool,
) (*RestakeManager, error) {
	restakeManager := &RestakeManager{
		version: version,

		cdc:            getCodec(),
		chainRouter:    chainRouter,
		connectionPool: connectionPool,
		gasManager:     gasManager,
		logger:         logger.With("module", "restake_manager"),

		configurationLoader: configurationLoader,

		debug_runSync: debug_runSync,
	}

	return restakeManager, nil
}

// runner.Task

func (rm *RestakeManager) Name() string {
	return "restake_manager"
}

func (rm *RestakeManager) Start(ctx context.Context) error {
	traceId := traceid.NewTraceId()
	logger := rm.logger.With("trace_id", traceId)
	logger.Debug("starting restake")

	// Run immediately, initially.
	nextRunTime := time.Now()

	for {
		logger.Info("waiting for next run", "next_run_time", nextRunTime)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(nextRunTime)):
		}

		// Reload the config
		localConfiguration := rm.mustLoadConfig()

		// Calculate the run deadline
		nextRunTime = time.Now().Add(localConfiguration.RunInterval())
		deadlineContext, cancelFunc := context.WithDeadline(ctx, nextRunTime)

		// Monitor balances
		rm.runOnce(deadlineContext, localConfiguration)

		// Cancel the context
		cancelFunc()
	}
}

func (rm *RestakeManager) Cleanup(ctx context.Context) error {
	return nil
}

// Public API

func (rm *RestakeManager) runOnce(ctx context.Context, localConfiguration *Configuration) {
	var err error

	defer func() {
		// Log errors, if one has been populated
		if err != nil {
			rm.logger.Error("encountered error in restaking run.", "error", err)
		} else {
			rm.logger.Info("finished a monitoring run.")
		}
	}()
	rm.logger.Debug("starting core restake loop")

	// Retryable chain registry client
	rawChainClient := chainregistry.NewChainRegistryClient(rm.logger, localConfiguration.ChainRegistryBaseUrl, localConfiguration.ValidatorRegistryBaseUrl)
	chainRegistryClient, err := chainregistry.NewRetryableChainRegistryClient(
		localConfiguration.NetworkRetryAttempts,
		localConfiguration.NetworkRetryDelay(),
		rawChainClient,
		rm.logger,
	)
	if err != nil {
		rm.logger.Error("unable to create a chain registry client", "error", err)
		return
	}
	rm.logger.Debug("created chain registry client")

	// Load Restake Configuration from registry
	registryConfiguration, err := chainRegistryClient.Validator(ctx, localConfiguration.TargetValidator)
	if err != nil {
		rm.logger.Error("failed to load configuration from Restake's validator registry", "error", err)
		return
	}
	rm.logger.Debug("loaded restake registry data", "registry_count", len(registryConfiguration.Chains))

	// Filter networks marked to ignore
	ignoreChainNames := localConfiguration.Ignores
	restakeChains := []chainregistry.RestakeInfo{}
	for _, chain := range registryConfiguration.Chains {
		logger := rm.logger.With("chain_id", chain.Name)

		shouldIgnore := false
		for _, ignore := range ignoreChainNames {
			if strings.EqualFold(chain.Name, ignore) {
				logger.Info("ignoring chain due to configuration file")
				shouldIgnore = true
			}
		}

		if !shouldIgnore {
			restakeChains = append(restakeChains, chain)
		}
	}
	rm.logger.Debug("determined chains to restake", "chain_count", len(restakeChains))

	// Run for each network
	results = []*RestakeResult{}
	for _, restakeChain := range restakeChains {
		wg.Add(1)

		// Print results whenever they all finish
		// Do this async so that the time.sleep() below tracks time correctly
		if rm.debug_runSync {
			rm.logger.Debug("running restake synchronously for debugging")
			rm.runRestakeForNetwork(
				ctx,
				localConfiguration,
				restakeChain,
				chainRegistryClient,
			)
			rm.logger.Debug("synchronously running runRestakeForNetwork has finished")

		} else {
			go rm.runRestakeForNetwork(
				ctx,
				localConfiguration,
				restakeChain,
				chainRegistryClient,
			)
		}

	}

	// Wait until all jobs time out, or finish
	rm.logger.Debug("all jobs kicked off")
	wg.Wait()
	rm.logger.Debug("all jobs finished")

	rm.waitForAndPrintResults()
}

// NOTE: This thread should be run from a goroutine, unless in debug mode.
func (rm *RestakeManager) waitForAndPrintResults() {
	wg.Wait()
	printResults(results, rm.logger)
}

// NOTE: This thread should be run from a goroutine, unless in debug mode.
func (rm *RestakeManager) runRestakeForNetwork(
	ctx context.Context,
	localConfiguration *Configuration,
	restakeChain chainregistry.RestakeInfo,
	chainRegistryClient chainregistry.ChainRegistryClient,
) {
	logger := rm.logger.With("chain_name", restakeChain.Name)

	// Results from the run
	var txHashes []string
	var err error

	defer func() {
		// Ensure we didn't crash from panic
		recoveredErr := recover()
		if recoveredErr != nil {
			err = util.InterfaceToError(recoveredErr)
		}

		if err != nil {
			logger.Error("restake failed with error", "error", err)
		}

		// Add results
		result := &RestakeResult{
			network:  restakeChain.Name,
			txHashes: txHashes,
			err:      err,
		}
		results = append(results, result)

		// Send health check if enabled
		if !strings.EqualFold(localConfiguration.HealthChecksPingKey, "") {
			healthClient := health.NewHealthClient(
				rm.logger,
				localConfiguration.HealthChecksApiKey,
				localConfiguration.HealthChecksPingKey,
				true,
				int(localConfiguration.RunIntervalSeconds),
				600, /* grace period, 10 minutes */
			)

			// ctx is canceled when restake is shutting down. A chain that was cut off by that did not fail, so report nothing for it.
			wasStoppedByShutdown := errors.Is(ctx.Err(), context.Canceled)

			if err == nil {
				err = healthClient.SendSuccess(restakeChain.Name)
			} else if wasStoppedByShutdown {
				logger.Info("not sending a healthchecks.io ping, the run was stopped by shutdown")
				err = nil
			} else {
				err = healthClient.SendFailure(restakeChain.Name)
			}

			if err != nil {
				logger.Error("unable to send healthchecks ping", "error", err)
			}

		} else {
			logger.Info("not sending healthchecks.io pings as they are disabled in config.")
		}

		// Leave wait group
		defer wg.Done()
	}()
	prefixedLogger := logger.ApplyPrefix(fmt.Sprintf("[%s]", restakeChain.Name))
	prefixedLogger.Info("starting restake for network")

	// Get the chain info
	prefixedLogger.Info("fetching chain registry data for chain...")
	var chainInfo *chainregistry.ChainInfo
	chainInfo, err = chainRegistryClient.ChainInfo(ctx, restakeChain.Name)
	if err != nil {
		return
	}

	// Derive info needed about the chain
	chainID := chainInfo.ChainID

	var stakingDenom string
	stakingDenom, err = chainInfo.StakingDenom()
	if err != nil {
		prefixedLogger.Error("failed to get staking denom", "error", err)
		return
	}

	var minimumRequiredReward math.LegacyDec
	minimumRequiredReward, err = math.LegacyNewDecFromStr(restakeChain.Restake.MinimumReward.String())
	if err != nil {
		prefixedLogger.Error("failed to parse minimum reward", "minimum_reward", restakeChain.Restake.MinimumReward.String(), "error", err)
		return
	}

	var feeDenom string
	feeDenom, err = chainInfo.FeeDenom()
	if err != nil {
		return
	}

	// Derive info needed about Restake
	validatorAddress := restakeChain.Address
	botAddress := restakeChain.Restake.Address

	// Fetch the asset list for the chain
	var assetList *chainregistry.AssetList
	assetList, err = chainRegistryClient.AssetList(ctx, restakeChain.Name)
	if err != nil {
		return
	}

	// Set minimum bot balance to be 1 fee token.
	var minimumRequiredBotBalance *sdk.Coin
	minimumRequiredBotBalance, err = assetList.OneToken(feeDenom)
	if err != nil {
		return
	}

	prefixedLogger.Info("finished fetching chain registry data")

	// Get an endpoint from the Router
	var grpcEndpoint string
	grpcEndpoint, err = rm.chainRouter.GrpcEndpoint(chainInfo.ChainID)
	if err != nil {
		return
	}

	// Bind up an RPC Client with some retries
	var rawRpcClient rpc.RpcClient
	rawRpcClient, err = rpc.NewGrpcClient(grpcEndpoint, rm.connectionPool, cdc, prefixedLogger)
	if err != nil {
		return
	}

	var rpcClient rpc.RpcClient
	rpcClient, err = rpc.NewRetryableRpcClient(
		localConfiguration.NetworkRetryAttempts,
		localConfiguration.NetworkRetryDelay(),
		rawRpcClient,
		prefixedLogger,
	)
	if err != nil {
		return
	}

	// Create a Grant manager
	var grantManager *grantManager
	grantManager, err = NewGrantManager(restakeChain.Restake.Address, chainID, prefixedLogger, rpcClient, stakingDenom, validatorAddress)
	if err != nil {
		return
	}

	// Create a tx provider
	slip44 := uint(chainInfo.Slip44)
	var signer crypto.BytesSigner
	signer, err = tx.GetSoftSigner(slip44, localConfiguration.BotMnemonic)
	if err != nil {
		return
	}

	txConfig := txauth.NewTxConfig(cdc, txauth.DefaultSignModes)

	var simulationManager tx.SimulationManager
	simulationManager, err = tx.NewSimulationManager(rpcClient, txConfig)
	if err != nil {
		return
	}

	var txProvider tx.TxProvider
	txProvider, err = tx.NewTxProvider(signer, chainID, feeDenom, localConfiguration.VersionedMemo(rm.version), prefixedLogger, simulationManager, txConfig)
	if err != nil {
		return
	}

	// Create a signing metadata provider
	var signingMetadataProvider *tx.SigningMetadataProvider
	signingMetadataProvider, err = tx.NewSigningMetadataProvider(chainID, rpcClient)
	if err != nil {
		return
	}

	// Create the tx broadcaster
	var broadcaster *tx.Broadcaster
	broadcaster, err = tx.NewDefaultBroadcaster(
		restakeChain.Name,
		chainInfo.Bech32Prefix,
		signer,
		rm.gasManager,
		prefixedLogger,
		rpcClient,
		signingMetadataProvider,
		txProvider,
		localConfiguration.TxPollAttempts,
		localConfiguration.TxPollDelay(),
		localConfiguration.NetworkRetryAttempts,
		localConfiguration.NetworkRetryDelay(),
	)
	if err != nil {
		return
	}

	var restakeClient *restakeClient
	restakeClient, err = NewRestakeClient(
		chainInfo.Bech32Prefix,
		chainID,
		feeDenom,
		stakingDenom,
		localConfiguration.BatchSize,
		validatorAddress,
		botAddress,
		minimumRequiredReward,
		minimumRequiredBotBalance,
		localConfiguration.MarkEmptyRestakeAsFailed,
		broadcaster,
		grantManager,
		prefixedLogger,
		rpcClient,
		signer,
	)
	if err != nil {
		return
	}

	txHashes, err = restakeClient.restake(ctx)
	prefixedLogger.Info("finished restaking")

	stringifiedTxHashes := ""
	if txHashes != nil {
		stringifiedTxHashes = arrays.Reduce(txHashes, func(accumulated, next string) string {
			return fmt.Sprintf("%s%s, ", accumulated, next)
		}, "")
	}
	prefixedLogger.Debug("verbose restake results", "tx_hashes", stringifiedTxHashes, "error", err)
}

// Results of running Restake on a given network
type RestakeResult struct {
	network  string
	txHashes []string
	err      error
}

type RestakeResults []*RestakeResult

func (rr RestakeResults) Len() int           { return len(rr) }
func (rr RestakeResults) Swap(i, j int)      { rr[i], rr[j] = rr[j], rr[i] }
func (rr RestakeResults) Less(i, j int) bool { return rr[i].network < rr[j].network }

func printResults(results RestakeResults, log *log.Logger) {
	sort.Sort(results)

	log.Info("Restake Results:")
	for _, result := range results {
		if result.err == nil {
			msg := fmt.Sprintf("✅ %s: Success", result.network)
			if len(result.txHashes) == 0 {
				msg = fmt.Sprintf("%s | 😬 No transactions sent. The restake website may mark you as offline.", msg)
			}

			log.Info(msg, "tx_hashes", result.txHashes)
		} else {
			log.Error(fmt.Sprintf("❌ %s: Failure", result.network), "error", result.err)
		}
	}
}

func (rm *RestakeManager) mustLoadConfig() *Configuration {
	for {
		config, err := rm.configurationLoader.LoadConfiguration()
		if err == nil {
			return config
		}

		rm.logger.Error("error reloading config. trying again...", "error", err)
		time.Sleep(30 * time.Second)
	}
}
