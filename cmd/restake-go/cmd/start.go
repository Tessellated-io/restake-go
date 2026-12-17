/*
Copyright © 2023 Tessellated <tessellated.io>
*/
package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"

	coregrpc "github.com/tessellated-io/fractal/core/grpc"
	coremetrics "github.com/tessellated-io/fractal/core/metrics"
	"github.com/tessellated-io/pickaxe/cosmos/tx"
	"github.com/tessellated-io/restake-go/restake"
	filerouter "github.com/tessellated-io/router/file"
)

var metricsPort uint16

// startCmd represents the start command
var startCmd = &cobra.Command{
	Use:          "start",
	Short:        "Start the Restake Service",
	Long:         `Starts the Restake Service with the given configuration.`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println()
		fmt.Println("============================================================")
		fmt.Println("Restake Go")
		fmt.Println()
		fmt.Println("A Product Of Tessellated // tessellated.io")
		fmt.Println("============================================================")
		fmt.Println("")

		ctx := cmd.Context()

		// Configuration loader
		configurationLoader, err := restake.NewConfigurationLoader(configurationDirectory, logger)
		if err != nil {
			return fmt.Errorf("unable to create a configuration loader: %w", err)
		}

		// Create Gas Manager
		gasPriceProvider, err := tx.NewFileGasPriceProvider(logger, configurationDirectory)
		if err != nil {
			return fmt.Errorf("unable to create a gas price provider: %w", err)
		}
		gasManager, err := tx.NewGeometricGasManager(
			0.00001, // step size
			0.01,    // max step size
			0.4,     // scale factor
			gasPriceProvider,
			logger,
		)
		if err != nil {
			return fmt.Errorf("unable to create a gas manager: %w", err)
		}

		// Create a file based router.
		fileRouterConfig := fmt.Sprintf("%s/%s", configurationDirectory, fileRouterConfigFilename)
		router, err := filerouter.NewRouter(fileRouterConfig)
		if err != nil {
			return fmt.Errorf("unable to create a chain router: %w", err)
		}

		// Build a metrics tracker
		metricsTracker, err := coremetrics.NewPrometheusMetrics("restake", []string{}, RestakeVersion, metricsPort, logger)
		if err != nil {
			return fmt.Errorf("unable to create metrics tracker: %w", err)
		}
		dialerFactory := coremetrics.NewMetricsTrackingConnFactory(metricsTracker)
		statsHandler := coremetrics.NewGrpcNetworkTrafficStatsHandler(metricsTracker, logger)

		// TODO: start the metrics tracker

		// Create a connection pool
		dialOpts := []grpc.DialOption{}
		connectionPool := coregrpc.NewConnectionPool(dialerFactory, statsHandler, dialOpts, logger)

		// Bundle up a Restake Manager
		restakeManager, err := restake.NewRestakeManager(RestakeVersion, configurationLoader, connectionPool, logger, router, gasManager, true)
		if err != nil {
			return fmt.Errorf("unable to create a restake manager: %w", err)
		}

		// Run!
		restakeManager.Start(ctx)

		return nil
	},
}

func init() {
}
