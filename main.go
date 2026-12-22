package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/ckotzbauer/libstandard"
	"github.com/l3montree-dev/devguard-k8s-image-inventory/kubernetes"

	"github.com/lmittmann/tint"
	"github.com/spf13/cobra"
)

// InitLogger initializes the logger with a tint handler.
// tint is a simple logging library that allows to add colors to the log output.
// this is obviously not required, but it makes the logs easier to read.
func initLogger() {
	// slog.HandlerOptions
	w := os.Stderr

	// set global logger with custom options
	slog.SetDefault(slog.New(
		tint.NewHandler(w, &tint.Options{
			Level:      slog.LevelDebug,
			TimeFormat: time.Kitchen,
			AddSource:  true,
		}),
	))
}

var (
	// Version sets the current Operator version
	Version = "0.0.1"
	Commit  = "main"
	Date    = ""
	BuiltBy = ""
)

func newRootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "devguard-k8s-image-inventory",
		Short: "An agent for cataloguing all k8s-cluster-images to devguard.",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			ProvidedConfig = &Config{}
			if err := libstandard.DefaultInitializer(ProvidedConfig, cmd, "config"); err != nil {
				return err
			}
			if ProvidedConfig.DevGuardTokenFile != "" {
				data, err := os.ReadFile(ProvidedConfig.DevGuardTokenFile)
				if err != nil {
					return fmt.Errorf("reading token file: %w", err)
				}
				ProvidedConfig.DevGuardToken = string(data)
			}
			return nil
		},
		Run: func(cmd *cobra.Command, args []string) {
			printVersion()

			if ProvidedConfig.Cron != "" {
				StartDaemon(ProvidedConfig.Cron, Version)
			} else {
				k8s := kubernetes.NewClient(ProvidedConfig.IgnoreAnnotations, ProvidedConfig.FallbackPullSecret)
				triv := NewTrivyScanner(libstandard.ToMap(ProvidedConfig.RegistryProxies), Version)
				p := NewProcessor(k8s, triv)
				p.ListenForPods()
			}

			slog.Info("webserver is running at port 8081")
			http.HandleFunc("/health", health)

			server := &http.Server{
				Addr:              ":8081",
				ReadHeaderTimeout: 3 * time.Second,
			}

			slog.Error("starting webserver failed", "err", server.ListenAndServe())
		},
	}

	libstandard.AddConfigFlag(rootCmd)
	libstandard.AddVerbosityFlag(rootCmd)
	rootCmd.PersistentFlags().String(ConfigKeyCron, "", "Backround-Service interval (CRON)")

	rootCmd.PersistentFlags().Bool(ConfigKeyIgnoreAnnotations, false, "Force analyzing of all images, including those from annotated pods.")

	rootCmd.PersistentFlags().String(ConfigKeyPodLabelSelector, "", "Kubernetes Label-Selector for pods.")
	rootCmd.PersistentFlags().String(ConfigKeyNamespaceLabelSelector, "", "Kubernetes Label-Selector for namespaces.")
	rootCmd.PersistentFlags().StringSlice(ConfigKeyIgnoreNamespaces, []string{}, "Names of namespaces to ignore. Takes precedence over the namespace label selector.")

	rootCmd.PersistentFlags().StringSlice(ConfigKeyRegistryProxy, []string{}, "Registry-Proxy")
	rootCmd.PersistentFlags().Int64(ConfigKeyJobTimeout, 60*60, "Job-Timeout")

	rootCmd.PersistentFlags().String(ConfigDevGuardProjectURL, "", "DevGuard Project URL")

	return rootCmd
}

func printVersion() {
	slog.Info("starting devguard-k8s-image-inventory", "version", Version, "commit", Commit, "date", Date, "builtBy", BuiltBy, "goVersion", runtime.Version())
}

func health(w http.ResponseWriter, req *http.Request) {
	w.WriteHeader(200)
	fmt.Fprint(w, "Running!")
}

func main() {
	initLogger()

	rootCmd := newRootCmd()
	err := rootCmd.Execute()
	if err != nil {
		panic(err)
	}
}
