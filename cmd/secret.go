package main

import (
	"errors"
	"fmt"
	"nexus/configcenter"
	"strings"

	"github.com/spf13/cobra"
)

// GetSecretCmd returns the `nexus secret` command group for reading and
// updating the persisted admin token directly in a node's database.
func GetSecretCmd() *cobra.Command {
	dbCfg := configcenter.DatabaseConfigFromEnv()
	var dbDriver, dbDSN string

	secretCmd := &cobra.Command{
		Use:   "secret",
		Short: "查看或修改管理员密码（admin token）",
	}
	flags := secretCmd.PersistentFlags()
	flags.StringVar(&dbDriver, "db-driver", dbCfg.Driver, "数据库驱动（默认取 RAFT_DB_DRIVER）")
	flags.StringVar(&dbDSN, "db-dsn", dbCfg.DSN, "数据库 DSN（默认取 RAFT_DB_DSN）")

	getCmd := &cobra.Command{
		Use:           "get",
		Short:         "获取当前持久化的管理员密码",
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

			token, err := store.GetAuthToken()
			if err != nil {
				return err
			}
			if token == "" {
				return errors.New("数据库中尚未初始化管理员密码")
			}
			fmt.Fprintln(cmd.OutOrStdout(), token)
			return nil
		},
	}

	setCmd := &cobra.Command{
		Use:           "set <new-token>",
		Short:         "修改持久化在数据库中的管理员密码",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			token := strings.TrimSpace(args[0])
			if token == "" {
				return errors.New("新密码不能为空")
			}
			store, err := configcenter.OpenStore(configcenter.DatabaseConfig{
				Driver: dbDriver,
				DSN:    dbDSN,
			})
			if err != nil {
				return err
			}
			defer store.Close()

			if err := store.SetAuthToken(token); err != nil {
				return err
			}
			return nil
		},
	}

	secretCmd.AddCommand(getCmd, setCmd)
	return secretCmd
}
