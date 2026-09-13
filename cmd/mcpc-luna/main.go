package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/LunaDeerTech/mcpc/internal/luna"
)

var version = "0.4.2"

func main() {
	command := "run"
	args := os.Args[1:]
	if len(args) > 0 && (args[0] == "run" || args[0] == "enroll" || args[0] == "version") {
		command, args = args[0], args[1:]
	}
	var err error
	switch command {
	case "enroll":
		err = enroll(args)
	case "version":
		fmt.Println("mcpc-luna " + version)
		return
	default:
		err = run(args)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcpc-luna:", err)
		os.Exit(1)
	}
}

func enroll(args []string) error {
	flags := flag.NewFlagSet("enroll", flag.ContinueOnError)
	terraURL := flags.String("terra", os.Getenv("MCPC_TERRA_URL"), "terra base URL")
	token := flags.String("token", "", "one-time enrollment token")
	config := flags.String("config", luna.DefaultConfigPath(), "configuration file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	client, err := luna.Enroll(context.Background(), *terraURL, *token, *config, version)
	if err != nil {
		return err
	}
	fmt.Printf("enrolled Luna %s (%s), config saved to %s\n", client.Config.Name, client.Config.LunaID, client.ConfigPath)
	return nil
}

func run(args []string) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	configPath := flags.String("config", luna.DefaultConfigPath(), "configuration file")
	terraURL := flags.String("terra", "", "override terra base URL")
	if err := flags.Parse(args); err != nil {
		return err
	}
	client, err := luna.Load(*configPath, version)
	if err != nil {
		return err
	}
	if *terraURL != "" {
		client.Config.TerraURL = *terraURL
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return client.Run(ctx)
}
