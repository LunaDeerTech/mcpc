package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/LunaDeerTech/mcpc/internal/luna"
)

var version = "0.6.1"

func main() {
	command := "run"
	args := os.Args[1:]
	if len(args) > 0 && (args[0] == "run" || args[0] == "start" || args[0] == "stop" || args[0] == "status" || args[0] == "enroll" || args[0] == "version") {
		command, args = args[0], args[1:]
	}
	var err error
	switch command {
	case "enroll":
		err = enroll(args)
	case "start":
		err = start(args)
	case "stop":
		err = stop(args)
	case "status":
		err = status(args)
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

func configFlag(name string) (*flag.FlagSet, *string) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	return flags, flags.String("config", luna.DefaultConfigPath(), "configuration file")
}

func start(args []string) error {
	flags, configPath := configFlag("start")
	if err := flags.Parse(args); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	pid, err := luna.Start(*configPath, version, executable)
	if err != nil {
		return err
	}
	fmt.Printf("Luna started (pid %d)\n", pid)
	return nil
}

func stop(args []string) error {
	flags, configPath := configFlag("stop")
	var expectedPID int
	flags.Func("pid", "require this running Luna process ID", func(value string) error {
		pid, err := strconv.Atoi(value)
		if err != nil || pid <= 0 {
			return errors.New("expected Luna PID must be a positive integer")
		}
		expectedPID = pid
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	var err error
	if expectedPID > 0 {
		err = luna.StopPID(*configPath, expectedPID)
	} else {
		err = luna.Stop(*configPath)
	}
	if err != nil {
		return err
	}
	fmt.Println("Luna stopped")
	return nil
}

func status(args []string) error {
	flags, configPath := configFlag("status")
	jsonOutput := flags.Bool("json", false, "write machine-readable JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	state, err := luna.Status(*configPath, version)
	if err != nil {
		return err
	}
	if *jsonOutput {
		data, err := json.Marshal(state)
		if err != nil {
			return err
		}
		fmt.Println(string(data))
		return nil
	}
	if state.Running {
		runningVersion := state.Version
		if runningVersion == "" {
			runningVersion = "unknown"
		}
		fmt.Printf("Luna running (pid %d, version %s)\n", state.PID, runningVersion)
	} else {
		fmt.Println("Luna stopped")
	}
	if state.Running && state.KeepAwake != nil {
		activity := "inactive"
		if state.KeepAwake.Active {
			activity = "active"
		}
		fmt.Printf("Keep-awake: %s (%s, managed by Terra)\n", state.KeepAwake.Mode, activity)
		if state.KeepAwake.Reason != "" {
			fmt.Println("Keep-awake reason:", state.KeepAwake.Reason)
		}
	}
	return nil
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
