package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/Nelathan/seki/internal/daemon"
	sekiexec "github.com/Nelathan/seki/internal/exec"
	"github.com/Nelathan/seki/internal/guide"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	sub := os.Args[1]
	args := os.Args[2:]

	switch sub {
	case "guide":
		fmt.Print(guide.Text)
	case "tools":
		runTools(args)
	case "daemon":
		runDaemon(args)
	case "eval":
		runEval(args)
	case "ping":
		runPing(args)
	case "sessions":
		runSessions(args)
	case "stop":
		runStop(args)
	case "-h", "--help", "help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "seki: unknown subcommand %q (run `seki help` or `seki guide`)\n", sub)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`seki — typed, roll-forward agent orchestration REPL

Usage:
  seki guide                             Print the self-describing language & runtime guide
  seki tools [--brief]                   List available high-leverage local CLI tools
  seki eval [--session ID] [cell | -]    Evaluate a cell (auto-starts daemon if needed)
  seki daemon [--sock PATH]              Run persistent daemon in foreground
  seki sessions [--sock PATH]            List active daemon sessions
  seki stop [--sock PATH]                Stop the running daemon
`)
}

func runTools(args []string) {
	fs := flag.NewFlagSet("tools", flag.ExitOnError)
	brief := fs.Bool("brief", false, "print a single comma-separated summary line")
	_ = fs.Parse(args)

	tools := sekiexec.ProbeLocalTools()
	if *brief {
		if line := sekiexec.FormatToolsBrief(tools); line != "" {
			fmt.Println(line)
		}
		return
	}
	for _, t := range tools {
		fmt.Printf("%s\t%s\n", t.Name, t.Path)
	}
}

func runDaemon(args []string) {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	sock := fs.String("sock", daemon.DefaultSockPath(), "unix socket path")
	stateDir := fs.String("state", daemon.DefaultStateDir(), "state directory")
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		extra := fs.Arg(0)
		if extra == "stop" {
			fmt.Fprintln(os.Stderr, `seki daemon: unexpected argument "stop" (did you mean: seki stop?)`)
		} else {
			fmt.Fprintf(os.Stderr, "seki daemon: unexpected argument %q (usage: seki daemon [--sock PATH] [--state DIR])\n", extra)
		}
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := daemon.NewServer(*sock, *stateDir)
	if err := srv.Serve(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "seki daemon: %v\n", err)
		os.Exit(1)
	}
}

func runEval(args []string) {
	defaultCwd, _ := os.Getwd()
	fs := flag.NewFlagSet("eval", flag.ExitOnError)
	session := fs.String("session", "default", "session ID")
	sock := fs.String("sock", daemon.DefaultSockPath(), "unix socket path")
	cwd := fs.String("cwd", defaultCwd, "working directory for local() targets")
	jsonOut := fs.Bool("json", false, "output raw JSON response")
	_ = fs.Parse(args)

	var cell string
	rest := fs.Args()
	if len(rest) == 0 || (len(rest) == 1 && rest[0] == "-") {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "seki eval: read stdin: %v\n", err)
			os.Exit(1)
		}
		cell = string(b)
	} else {
		cell = strings.Join(rest, " ")
	}

	if err := daemon.EnsureRunning(*sock); err != nil {
		fmt.Fprintf(os.Stderr, "seki eval: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	resp, err := daemon.SendContext(ctx, *sock, daemon.Request{
		Method:  "eval",
		Session: *session,
		Cell:    cell,
		Cwd:     *cwd,
		Env:     os.Environ(),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "seki eval: %v\n", err)
		os.Exit(1)
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(resp)
		if !resp.OK {
			os.Exit(1)
		}
		return
	}

	for _, r := range resp.Receipts {
		fmt.Println(r)
	}
	for _, em := range resp.Emits {
		if em.Label != "" {
			fmt.Printf("--- emit: %s ---\n", em.Label)
		} else {
			fmt.Println("--- emit ---")
		}
		fmt.Println(em.Text)
	}
	if resp.Failure != nil {
		fmt.Println(resp.Failure.Formatted)
		os.Exit(1)
	}
}

func runSessions(args []string) {
	fs := flag.NewFlagSet("sessions", flag.ExitOnError)
	sock := fs.String("sock", daemon.DefaultSockPath(), "unix socket path")
	_ = fs.Parse(args)

	resp, err := daemon.Send(*sock, daemon.Request{Method: "sessions"})
	if err != nil {
		fmt.Fprintf(os.Stderr, "seki sessions: %v\n", err)
		os.Exit(1)
	}
	for _, s := range resp.Sessions {
		fmt.Printf("%s\thandles=%d\teffects=%d\tturns=%d\n", s.ID, s.Handles, s.Effects, s.Turns)
	}
}

func runStop(args []string) {
	fs := flag.NewFlagSet("stop", flag.ExitOnError)
	sock := fs.String("sock", daemon.DefaultSockPath(), "unix socket path")
	_ = fs.Parse(args)

	if _, err := daemon.Send(*sock, daemon.Request{Method: "shutdown"}); err != nil {
		fmt.Fprintf(os.Stderr, "seki stop: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("seki daemon stopped")
}

func runPing(args []string) {
	fs := flag.NewFlagSet("ping", flag.ExitOnError)
	sock := fs.String("sock", daemon.DefaultSockPath(), "unix socket path")
	_ = fs.Parse(args)

	if err := daemon.EnsureRunning(*sock); err != nil {
		fmt.Fprintf(os.Stderr, "seki ping: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(*sock)
}
