// Command slipway builds, signs, publishes and runs releases of anything.
package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/LuminaMinecraft/slipway/internal/agent"
	"github.com/LuminaMinecraft/slipway/internal/project"
	"github.com/LuminaMinecraft/slipway/internal/release"
	"github.com/LuminaMinecraft/slipway/internal/store"
)

var version = "dev" // set with -ldflags "-X main.version=..."

const usage = `slipway ships releases of anything: verified, checked, and undone if they fail.

In a project:
  init      [-app NAME] [-kind service|plugin|library]   write slipway.json for the detected stack
  keygen    [-out FILE]                                  create a signing key
  pubkey                                                 print the public half of SLIPWAY_SIGNING_KEY
  pack      [-version V] [-target OS/ARCH] [-out DIR]    build and archive one platform
  publish   [-version V] [-from DIR] [-channel A,B]      sign and upload everything packed
  promote   -version V -channel A,B                      point channels at a published version

On a server (all take -config FILE, default slipway.agent.json):
  run                                run the app and keep it up to date
  status                             show active, waiting and blocked versions
  check                              look for updates now
  rollback  [-app NAME]              go back to the previous version and block this one
  unblock   [-app NAME] -version V   allow a blocked version to be tried again
  fetch     -to DIR [-version V]     verify and unpack without running (images, init containers)

Secrets come from the environment, or from a file named by the same variable plus _FILE:
  SLIPWAY_SIGNING_KEY   private key, needed to publish and promote
  SLIPWAY_TOKEN         access to the store
  SLIPWAY_WEBHOOK       Discord or Slack webhook for server messages
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	code, err := dispatch(ctx, os.Args[1], os.Args[2:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "slipway:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func dispatch(ctx context.Context, cmd string, args []string) (int, error) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	switch cmd {
	case "init":
		app := fs.String("app", "", "app name (default: folder name)")
		kind := fs.String("kind", project.KindService, "service, plugin or library")
		if err := parse(fs, args); err != nil {
			return 2, err
		}
		stack, err := project.Init(".", *app, *kind)
		if err == nil {
			fmt.Printf("wrote %s for a %s %s; check the commands in it before you rely on them\n", project.FileName, stack, *kind)
		}
		return 0, err
	case "keygen":
		out := fs.String("out", "", "private key file (default: slipway/signing.key in your user config folder)")
		if err := parse(fs, args); err != nil {
			return 2, err
		}
		return 0, keygen(*out)
	case "pubkey":
		if err := parse(fs, args); err != nil {
			return 2, err
		}
		key, err := signingKey()
		if err == nil {
			fmt.Println(release.FormatPublic(key.Public().(ed25519.PublicKey)))
		}
		return 0, err
	case "pack", "publish", "promote":
		return 0, build(ctx, cmd, fs, args)
	case "run", "status", "check", "rollback", "unblock", "fetch":
		return server(ctx, cmd, fs, args)
	case "version", "-v", "--version":
		if err := parse(fs, args); err != nil {
			return 2, err
		}
		fmt.Println("slipway", version)
		return 0, nil
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0, nil
	}
	fmt.Fprint(os.Stderr, usage)
	return 2, fmt.Errorf("unknown command %q", cmd)
}

// parse accepts options only. Without the check for leftovers, "status oops -config X" would
// quietly ignore -config, because options end at the first other word.
func parse(fs *flag.FlagSet, args []string) error {
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Print(usage)
		os.Exit(0)
	}
	if err != nil {
		return fmt.Errorf("%s: %w; see slipway help", fs.Name(), err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: did not expect %q; options are written as -name value, see slipway help", fs.Name(), fs.Arg(0))
	}
	return nil
}

func signingKey() (ed25519.PrivateKey, error) {
	text, err := agent.Secret("SLIPWAY_SIGNING_KEY")
	if err != nil {
		return nil, err
	}
	if text == "" {
		return nil, errors.New("set SLIPWAY_SIGNING_KEY, or SLIPWAY_SIGNING_KEY_FILE to the file that slipway keygen wrote")
	}
	key, err := release.ParsePrivate(text)
	if err != nil {
		return nil, fmt.Errorf("SLIPWAY_SIGNING_KEY: %w", err)
	}
	return key, nil
}

func keygen(out string) error {
	if out == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		out = filepath.Join(dir, "slipway", "signing.key")
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return err
		}
	}
	private, public, err := release.NewKey()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, private)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	fmt.Printf("private key: %s  (keep it secret; store it as SLIPWAY_SIGNING_KEY)\npublic key:  %s  (goes in every server's config)\n", out, public)
	return nil
}

// tagVersion reads the version from the CI tag: v1.2.3 becomes 1.2.3.
func tagVersion() string {
	if os.Getenv("GITHUB_REF_TYPE") != "tag" {
		return ""
	}
	return strings.TrimPrefix(os.Getenv("GITHUB_REF_NAME"), "v")
}

func build(ctx context.Context, cmd string, fs *flag.FlagSet, args []string) error {
	v := fs.String("version", tagVersion(), "version (default: the pushed tag)")
	target := fs.String("target", "", "platform such as linux/arm64, or any")
	dir := fs.String(map[string]string{"pack": "out", "publish": "from", "promote": "from"}[cmd], "dist/slipway", "archive folder")
	channel := fs.String("channel", "", "comma-separated channels (default: from the version, so 1.2.0-rc.1 goes to rc)")
	storeSpec := fs.String("store", "", "overrides the store in slipway.json")
	noBuild := fs.Bool("skip-build", false, "pack what is already built")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *v == "" {
		return errors.New("-version is required")
	}
	p, err := project.Load(".")
	if err != nil {
		return err
	}
	if cmd == "pack" {
		path, err := p.Pack(ctx, ".", *v, *target, *dir, !*noBuild)
		if err == nil {
			fmt.Println(path)
		}
		return err
	}
	if *channel == "" {
		if cmd == "promote" {
			return errors.New("-channel is required")
		}
		if *channel = release.ChannelFor(*v); *channel == "" {
			return fmt.Errorf("%s is a pre-release without a name such as rc or beta; say where it goes with -channel", *v)
		}
	}
	channels := strings.Split(*channel, ",")
	if len(p.Registry) > 0 && len(channels) > 1 {
		return errors.New("a registry takes one channel at a time; publish to one, then to the other")
	}
	if len(p.Files) > 0 {
		if *storeSpec == "" {
			*storeSpec = p.Store
		}
		token, err := agent.Secret("SLIPWAY_TOKEN")
		if err != nil {
			return err
		}
		s, err := store.OpenWritable(*storeSpec, token)
		if err != nil {
			return err
		}
		private, err := signingKey()
		if err != nil {
			return err
		}
		key, err := p.Signer(private)
		if err != nil {
			return err
		}
		if cmd == "promote" {
			err = project.Promote(ctx, s, key, p.App, *v, channels)
		} else {
			err = p.Publish(ctx, s, key, *v, *dir, channels)
		}
		if err != nil {
			return err
		}
	} else if cmd == "promote" {
		return errors.New("libraries are promoted in their own registry")
	}
	if cmd == "publish" {
		if err := p.PublishRegistry(ctx, ".", *v, channels[0]); err != nil {
			return err
		}
	}
	fmt.Printf("%s %s is on %s\n", p.App, *v, strings.Join(channels, ", "))
	return nil
}

func server(ctx context.Context, cmd string, fs *flag.FlagSet, args []string) (int, error) {
	path := fs.String("config", "slipway.agent.json", "server configuration")
	app := fs.String("app", "", "which app, if several are followed")
	v := fs.String("version", "", "version")
	to := fs.String("to", "", "destination folder")
	if err := parse(fs, args); err != nil {
		return 2, err
	}
	cfg, err := agent.LoadConfig(*path)
	if err != nil {
		return 1, err
	}
	switch cmd {
	case "run":
		return agent.Run(ctx, cfg, os.Stdin, os.Stdout)
	case "status":
		text, err := agent.Status(cfg)
		fmt.Print(text)
		return 0, err
	case "fetch":
		if *to == "" {
			return 1, errors.New("-to is required")
		}
		if *v != "" {
			if cfg.Service == nil {
				return 1, errors.New("-version needs a service in the config; pin plugins there instead")
			}
			cfg.Service.Pin = *v
		}
		got, err := agent.Fetch(ctx, cfg, *to)
		for name, m := range got {
			fmt.Printf("%s %s\n", name, m.Version)
		}
		return 0, err
	}
	msg, err := agent.Send(cfg, agent.Request{Action: cmd, App: *app, Version: *v})
	if err == nil {
		fmt.Println(msg)
	}
	return 0, err
}
