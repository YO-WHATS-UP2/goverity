// Command goverity verifies Go modules and binaries against their source.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/YO-WHATS-UP2/goverity/internal/proxy"
)

const usage = `usage: goverity <command> [flags] [args]

commands:
  info   <module>@<version>   print the proxy's .info (with Origin)
  latest <module>             print the proxy's @latest .info
  list   <module>             list known versions
  mod    <module>@<version>   print the go.mod served by the proxy
  check  <module>@<version>   verify the proxy's copy against the source repository
`

// errUsage marks errors that should print usage and exit 2.
var errUsage = errors.New("usage error")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "info", "latest", "list", "mod":
		err = runProxy(ctx, cmd, rest, stdout)
	case "check":
		err = runCheck(ctx, rest, stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		err = fmt.Errorf("%w: unknown command %q", errUsage, cmd)
	}
	var ee exitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.code
	case errors.Is(err, errUsage):
		fmt.Fprintf(stderr, "goverity: %v\n\n%s", err, usage)
		return 2
	default:
		fmt.Fprintf(stderr, "goverity: %v\n", err)
		return 1
	}
}

// commonFlags are shared by commands that talk to a proxy.
type commonFlags struct {
	proxyURL string
	timeout  time.Duration
}

func (c *commonFlags) register(fs *flag.FlagSet) {
	def := proxy.DefaultURL
	if env := firstProxy(os.Getenv("GOPROXY")); env != "" {
		def = env
	}
	fs.StringVar(&c.proxyURL, "proxy", def, "module proxy base URL")
	fs.DurationVar(&c.timeout, "timeout", 60*time.Second, "overall timeout")
}

// firstProxy returns the first HTTP(S) entry of a GOPROXY list, or "".
func firstProxy(goproxy string) string {
	for _, p := range strings.FieldsFunc(goproxy, func(r rune) bool { return r == ',' || r == '|' }) {
		if strings.HasPrefix(p, "https://") || strings.HasPrefix(p, "http://") {
			return p
		}
	}
	return ""
}

func runProxy(ctx context.Context, cmd string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var cf commonFlags
	cf.register(fs)
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("%w: %s takes exactly one argument", errUsage, cmd)
	}
	arg := fs.Arg(0)

	ctx, cancel := context.WithTimeout(ctx, cf.timeout)
	defer cancel()
	c := proxy.New(cf.proxyURL)

	switch cmd {
	case "info", "mod":
		mod, ver, ok := strings.Cut(arg, "@")
		if !ok || mod == "" || ver == "" {
			return fmt.Errorf("%w: want <module>@<version>, got %q", errUsage, arg)
		}
		if cmd == "mod" {
			b, err := c.Mod(ctx, mod, ver)
			if err != nil {
				return err
			}
			_, err = stdout.Write(b)
			return err
		}
		info, err := c.Info(ctx, mod, ver)
		if err != nil {
			return err
		}
		return printJSON(stdout, info)
	case "latest":
		info, err := c.Latest(ctx, arg)
		if err != nil {
			return err
		}
		return printJSON(stdout, info)
	case "list":
		vs, err := c.List(ctx, arg)
		if err != nil {
			return err
		}
		for _, v := range vs {
			fmt.Fprintln(stdout, v)
		}
		return nil
	}
	return fmt.Errorf("unreachable: %s", cmd)
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
