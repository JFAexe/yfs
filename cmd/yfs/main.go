package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/urfave/cli/v3"

	pkgcli "github.com/JFAexe/pkg/cli"
	"github.com/JFAexe/pkg/fileserver"
	"github.com/JFAexe/pkg/mime"
	"github.com/JFAexe/pkg/mime/typemap"
	"github.com/JFAexe/pkg/staticfs"
)

var (
	version = "custom"
	commit  = "unknown"
	date    = "unknown date"
)

const (
	flagInput      = "input"
	flagAddress    = "address"
	flagPort       = "port"
	flagTrustProxy = "trust-proxy"
	flagDownload   = "download"
	flagMime       = "mime"
	flagMimeFile   = "mime-file"
)

var app = &cli.Command{
	Name:    "yfs",
	Usage:   "tiny go yaml file server",
	Version: fmt.Sprintf("%s (%s) built using %s at %s", version, commit, runtime.Version(), date),
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:    flagInput,
			Aliases: []string{"i"},
			Sources: cli.EnvVars("YFS_INPUT_FILE"),
			Value:   "-",
			Usage:   "input file path\nreads from stdin if not specified or set to '-'",
			Config: cli.StringConfig{
				TrimSpace: true,
			},
		},
		&cli.StringFlag{
			Name:    flagAddress,
			Aliases: []string{"a"},
			Sources: cli.EnvVars("YFS_ADDRESS"),
			Value:   "0.0.0.0",
			Usage:   "address used by the server\nsupports IPv4 and IPv6 format",
			Config: cli.StringConfig{
				TrimSpace: true,
			},
		},
		&cli.IntFlag{
			Name:    flagPort,
			Aliases: []string{"p"},
			Sources: cli.EnvVars("YFS_PORT"),
			Usage:   "port used by the server\nselects a random port if not specified or set to 0",
		},
		&cli.BoolFlag{
			Name:    flagTrustProxy,
			Aliases: []string{"t"},
			Sources: cli.EnvVars("YFS_TRUST_PROXY"),
			Usage:   "allow server to identify base path by `X-Forwarded-Prefix` header",
		},
		&cli.BoolFlag{
			Name:    flagDownload,
			Aliases: []string{"d"},
			Sources: cli.EnvVars("YFS_DOWNLOAD"),
			Usage:   "allow users download files and directories via `download` param\ndirectories support `zip` and `tgz` archive formats",
		},
		&cli.StringMapFlag{
			Name:    flagMime,
			Aliases: []string{"m"},
			Usage:   "list of mime types for file formats\nformat: extension=mime",
			Config: cli.StringConfig{
				TrimSpace: true,
			},
		},
		&cli.StringSliceFlag{
			Name:    flagMimeFile,
			Aliases: []string{"f"},
			Usage:   "list of mime type file paths\nglobs are not allowed",
			Config: cli.StringConfig{
				TrimSpace: true,
			},
		},
	},
	Metadata: map[string]any{
		"name": os.Args[0],
		"notes": []string{
			"Does not render `index.html` as a directory index",
			"Does not provide auth, or compression",
			"Supports base path prefix via `X-Forwarded-Prefix` header",
			"Supports fetching files and directories as archives via `download` param",
			"Supports multiple yaml documents in a single input",
			"Accepts an array of objects with `path` and `data` keys",
			"Text values can be raw text or base64 with `!!binary` tag",
			"Passed mime types and read mime files take precedence over system defaults",
			"Read mime files are parsed after passed mime types",
		},
	},
	Action: run,
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	cli.RootCommandHelpTemplate = pkgcli.HelpTemplate
	cli.FlagStringer = pkgcli.FlagStringer

	if err := app.Run(ctx, os.Args); err != nil {
		fmt.Fprintln(os.Stderr, err)

		os.Exit(1)
	}
}

func run(ctx context.Context, cmd *cli.Command) (err error) {
	var (
		inputPath     = cmd.String(flagInput)
		listenAddress = cmd.String(flagAddress)
		listenPort    = cmd.Int(flagPort)
		trustProxy    = cmd.Bool(flagTrustProxy)
		download      = cmd.Bool(flagDownload)
		mimes         = cmd.StringMap(flagMime)
		mimeFiles     = cmd.StringSlice(flagMimeFile)

		inputFile = os.Stdin
	)

	if inputPath = strings.TrimSpace(inputPath); inputPath != "" && inputPath != "-" {
		abs, err := filepath.Abs(inputPath)
		if err != nil {
			return fmt.Errorf("failed to get abs path for input file: %w", err)
		}

		if inputFile, err = os.Open(abs); err != nil {
			return fmt.Errorf("failed to open input file: %w", err)
		}
		defer inputFile.Close() //nolint:errcheck
	}

	if mimes, err = typemap.Parse(mimes); err != nil {
		return fmt.Errorf("failed to parse mime type values: %w", err)
	}

	for _, path := range mimeFiles {
		types, err := readTypeMapFile(ctx, path)
		if err != nil {
			return err
		}

		maps.Copy(mimes, types)
	}

	if err := mime.BatchRegister(mimes); err != nil {
		return fmt.Errorf("failed to register mime types: %w", err)
	}

	sys, err := initFS(ctx, inputFile)
	if err != nil {
		return fmt.Errorf("failed to initialize fs: %w", err)
	}

	fsv, err := fileserver.New(sys, fileserver.WithTrustProxy(trustProxy), fileserver.WithDownload(download))
	if err != nil {
		return fmt.Errorf("failed to initialize file server: %w", err)
	}

	var (
		ech = make(chan error, 1)
		srv = &http.Server{
			Handler: fsv,
		}
	)

	defer close(ech)

	lnr, err := net.Listen("tcp", net.JoinHostPort(listenAddress, strconv.Itoa(max(0, listenPort))))
	if err != nil {
		return fmt.Errorf("failed to listen on specified address: %w", err)
	}
	defer lnr.Close() //nolint:errcheck

	go func() {
		if err := srv.Serve(lnr); err != nil && !errors.Is(err, http.ErrServerClosed) {
			ech <- fmt.Errorf("failed to serve: %w", err)
		}
	}()

	_, port, _ := net.SplitHostPort(lnr.Addr().String())

	fmt.Fprintln(os.Stdout, &url.URL{Scheme: "http", Host: net.JoinHostPort(listenAddress, port)}) //nolint:errcheck

	select {
	case err := <-ech:
		return err
	case <-ctx.Done():
		scx, cancel := context.WithTimeout(context.Background(), time.Second*5)
		defer cancel()

		if err := srv.Shutdown(scx); err != nil {
			return fmt.Errorf("failed to shutdown server: %w", err)
		}

		return nil
	}
}

func initFS(ctx context.Context, file *os.File) (*staticfs.FS, error) {
	rcx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		files []staticfs.File

		dec = yaml.NewDecoder(pkgcli.ContextReader(rcx, file), yaml.CustomUnmarshalerContext(func(ctx context.Context, d *[]byte, r []byte) error {
			var s string

			if err := yaml.UnmarshalContext(ctx, r, &s); err != nil {
				return err
			}

			*d = []byte(s)

			return nil
		}))
	)

	for {
		var temp []struct {
			Path string `yaml:"path"`
			Data []byte `yaml:"data"`
		}

		if err := dec.DecodeContext(rcx, &temp); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}

			return nil, fmt.Errorf("failed to decode raw file: %w", err)
		}

		for _, f := range temp {
			files = append(files, staticfs.File{
				Path: f.Path,
				Data: f.Data,
			})
		}
	}

	return staticfs.New(files, staticfs.WithOverwrite(true))
}

func readTypeMapFile(ctx context.Context, path string) (map[string]string, error) {
	if path := strings.TrimSpace(path); path == "" {
		return nil, nil
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("failed to get abs path for mime types file: %w", err)
	}

	file, err := os.Open(abs)
	if err != nil {
		return nil, fmt.Errorf("failed to open mime types file: %w", err)
	}
	defer file.Close() //nolint:errcheck

	rcx, cancel := context.WithCancel(ctx)
	defer cancel()

	var mimes mime.Map

	if err := typemap.NewDecoder(pkgcli.ContextReader(rcx, file), typemap.WithDecoderAddDot(true), typemap.WithDecoderNormalize(true)).Decode(&mimes); err != nil {
		return nil, fmt.Errorf("failed to parse mime types: %w", err)
	}

	return mimes, nil
}
