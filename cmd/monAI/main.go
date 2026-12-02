// Command monAI runs the AI subscription quota monitoring service.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"monAI/internal/app"
	"monAI/internal/config"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "monAI:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		envFile     = flag.String("env", ".env", "path to the .env configuration file")
		checkOnly   = flag.Bool("check", false, "validate configuration and exit")
		printConfig = flag.Bool("print-config", false, "print the resolved configuration (secrets redacted) and exit")
	)
	flag.Parse()

	cfg, err := config.Load(*envFile)
	if err != nil {
		return err
	}
	if *printConfig {
		printResolved(cfg)
		return nil
	}
	if *checkOnly {
		fmt.Println("configuration OK")
		return nil
	}

	application, err := app.New(cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return application.Run(ctx)
}

// printResolved shows non-secret configuration so operators can verify their
// .env without ever printing credentials.
func printResolved(cfg *config.Config) {
	fmt.Printf("app_env:        %s\n", cfg.AppEnv)
	fmt.Printf("log_level:      %s\n", cfg.LogLevel)
	fmt.Printf("timezone:       %s\n", cfg.Timezone)
	fmt.Printf("database_path:  %s\n", cfg.DatabasePath)
	fmt.Printf("api:            %s:%d auth=%v health_public=%v rate_limit=%d/min\n",
		cfg.API.Host, cfg.API.Port, cfg.API.AuthEnabled, cfg.API.HealthPublic, cfg.API.RateLimitPerMin)
	fmt.Printf("telegram:       enabled=%v chats=%d users=%d\n",
		cfg.Telegram.Enabled, len(cfg.Telegram.AllowedChatIDs), len(cfg.Telegram.AllowedUserIDs))
	for _, p := range cfg.Providers {
		fmt.Printf("provider %-8s enabled=%v\n", p.ID, p.Enabled)
		for _, a := range p.Accounts {
			keys := make([]string, 0, len(a.Credentials))
			for k := range a.Credentials {
				keys = append(keys, k)
			}
			fmt.Printf("  account %-12s name=%-16q enabled=%v credentials=%v\n", a.ID, a.Name, a.Enabled, keys)
		}
	}
}
