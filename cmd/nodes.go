package main

import (
	"fmt"
	"nexus/configcenter"

	"github.com/spf13/cobra"
)

// GetNodesCmd returns the `nexus nodes` command for listing persisted cluster
// members from the database's node_configs table.
func GetNodesCmd() *cobra.Command {
	dbCfg := configcenter.DatabaseConfigFromEnv()
	var dbDriver, dbDSN string

	cmd := &cobra.Command{
		Use:           "nodes",
		Short:         "查看数据库中持久化的集群节点列表",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, err := configcenter.OpenStore(configcenter.DatabaseConfig{
				Driver: dbDriver,
				DSN:    dbDSN,
			})
			if err != nil {
				return err
			}
			defer store.Close()

			nodes, err := store.ListNodes()
			if err != nil {
				return err
			}
			for _, n := range nodes {
				fmt.Fprintln(cmd.OutOrStdout(), n.Address())
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&dbDriver, "db-driver", dbCfg.Driver, "数据库驱动（默认取 RAFT_DB_DRIVER）")
	flags.StringVar(&dbDSN, "db-dsn", dbCfg.DSN, "数据库 DSN（默认取 RAFT_DB_DSN）")
	return cmd
}
