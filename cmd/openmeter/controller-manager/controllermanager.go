// SPDX-License-Identifier: AGPL-3.0-only

package controllermanager

import (
	"flag"
	"fmt"
	"os"

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/instrumentation/buildinfo"
	"go.miloapis.com/instrumentation/logging"
	"go.miloapis.com/openmeter-provider/internal/config"
	"go.miloapis.com/openmeter-provider/internal/controller"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
	"go.miloapis.com/openmeter-provider/internal/stripe"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

var (
	scheme = runtime.NewScheme()
	codecs = serializer.NewCodecFactory(scheme, serializer.EnableStrict)
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(config.AddToScheme(scheme))
	utilruntime.Must(config.RegisterDefaults(scheme))
	utilruntime.Must(billingv1alpha1.AddToScheme(scheme))
	utilruntime.Must(stripev1alpha1.AddToScheme(scheme))
}

func newControllerManagerCommand(info BuildInfo) *cobra.Command {
	var (
		enableLeaderElection    bool
		leaderElectionNamespace string
		probeAddr               string
		serverConfigFile        string
		stripeAPIKeyFile        string
	)

	opts := zap.Options{}

	cmd := &cobra.Command{
		Use:   "controller-manager",
		Short: "Run the openmeter-provider controller manager (controller-runtime manager)",
		RunE: func(cmd *cobra.Command, args []string) error {
			buildinfo.SetVersion(info.Version)
			ctrl.SetLogger(logging.New(&opts))

			setupLog := ctrl.Log.WithName("setup")
			setupLog.Info("starting openmeter-provider operator",
				"version", info.Version,
				"gitCommit", info.GitCommit,
				"gitTreeState", info.GitTreeState,
				"buildDate", info.BuildDate,
			)

			var serverConfig config.OpenMeterProviderOperator
			var configData []byte
			if len(serverConfigFile) > 0 {
				var err error
				configData, err = os.ReadFile(serverConfigFile)
				if err != nil {
					return fmt.Errorf("reading server config from %q: %w", serverConfigFile, err)
				}
			}

			if err := runtime.DecodeInto(codecs.UniversalDecoder(), configData, &serverConfig); err != nil {
				return fmt.Errorf("decoding server config: %w", err)
			}

			setupLog.Info("server config loaded", "kubeconfigPath", serverConfig.KubeconfigPath)

			cfg, err := serverConfig.RestConfig()
			if err != nil {
				return fmt.Errorf("loading rest config: %w", err)
			}

			ctx := ctrl.SetupSignalHandler()

			bootstrapClient, err := client.New(cfg, client.Options{Scheme: scheme})
			if err != nil {
				return fmt.Errorf("creating bootstrap client: %w", err)
			}

			// The metrics endpoint's authn/authz filter must validate scrape
			// requests against the LOCAL cluster (where the scraper and this
			// pod live), not the Milo control plane that `cfg` may point at
			// via KubeconfigPath. Resolve the local config via the standard
			// in-cluster / KUBECONFIG resolution.
			metricsAuthConfig, err := ctrl.GetConfig()
			if err != nil {
				return fmt.Errorf("loading local rest config for metrics auth: %w", err)
			}

			metricsServerOptions := serverConfig.MetricsServer.Options(ctx, bootstrapClient, metricsAuthConfig)

			// Leader election's Lease also lives on the LOCAL cluster (this
			// Deployment's own namespace), not the Milo control plane `cfg`
			// points at via KubeconfigPath. Without this override, election
			// permanently fails on every replica: the Lease create call goes
			// to the Milo control plane, which has no namespace matching
			// this Deployment's own.
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme:                  scheme,
				Metrics:                 metricsServerOptions,
				HealthProbeBindAddress:  probeAddr,
				LeaderElection:          enableLeaderElection,
				LeaderElectionID:        "openmeter-provider.miloapis.com",
				LeaderElectionNamespace: leaderElectionNamespace,
				LeaderElectionConfig:    metricsAuthConfig,
				Controller:              ctrlconfig.Controller{ReconciliationTimeout: reconcileTimeout},
			})
			if err != nil {
				return fmt.Errorf("starting manager: %w", err)
			}

			if serverConfig.OpenMeter != nil {
				if err := serverConfig.OpenMeter.NewAccounts.Validate(); err != nil {
					return err
				}
				openMeterClient, err := openmeter.NewClient(
					serverConfig.OpenMeter.ServerURL,
					serverConfig.OpenMeter.APISecret,
				)
				if err != nil {
					return fmt.Errorf("creating OpenMeter client: %w", err)
				}
				if err = (&controller.MeterDefinitionReconciler{
					OpenMeterClient: openMeterClient,
				}).SetupWithManager(mgr); err != nil {
					return fmt.Errorf("creating MeterDefinition controller: %w", err)
				}
				// Every Invoice links to its Stripe page, so the key is
				// required: fail now rather than run without the links.
				stripeInvoices, err := stripe.NewInvoices(stripeAPIKeyFile)
				if err != nil {
					return fmt.Errorf("--stripe-api-key-file: %w", err)
				}
				invoiceWriter, err := newInvoiceWriter(serverConfig.InvoiceWriter)
				if err != nil {
					return err
				}
				if err = (&controller.BillingAccountReconciler{
					OpenMeterClient: openMeterClient,
					Stripe:          stripeInvoices,
					InvoiceWriter:   invoiceWriter,
				}).SetupWithManager(mgr); err != nil {
					return fmt.Errorf("creating BillingAccount controller: %w", err)
				}
				if err = (&controller.OfferReconciler{
					OpenMeterClient: openMeterClient,
				}).SetupWithManager(mgr); err != nil {
					return fmt.Errorf("creating Offer controller: %w", err)
				}
				if err = (&controller.BillingEntitlementReconciler{
					OpenMeterClient:            openMeterClient,
					BillingInvoicesNewAccounts: serverConfig.OpenMeter.NewAccounts == config.AccountInvoicerBilling,
				}).SetupWithManager(mgr); err != nil {
					return fmt.Errorf("creating BillingEntitlement controller: %w", err)
				}
				invoiceRequests := &controller.InvoiceRequestReconciler{
					OpenMeterClient: openMeterClient,
				}
				if err = invoiceRequests.SetupWithManager(mgr); err != nil {
					return fmt.Errorf("creating InvoiceRequest controller: %w", err)
				}
				if err = (&controller.ChargeReleaseReconciler{}).SetupWithManager(mgr); err != nil {
					return fmt.Errorf("creating charge release controller: %w", err)
				}
				if err := controller.AddIndexers(ctx, mgr.GetFieldIndexer()); err != nil {
					return fmt.Errorf("adding indexers: %w", err)
				}
				setupLog.Info("OpenMeter meter-definition, billing-account, offer, and billing-entitlement controllers registered",
					"server", serverConfig.OpenMeter.ServerURL)
			} else {
				setupLog.Info("openMeter not configured; meter-definition, billing-account, offer, and billing-entitlement controllers disabled")
			}

			if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
				return fmt.Errorf("setting up health check: %w", err)
			}
			// The Lease above is on the local cluster, so losing Milo never
			// costs this replica its leadership: liveness has to notice.
			milo := newMiloCheck(mgr.GetAPIReader())
			if err := mgr.Add(milo); err != nil {
				return fmt.Errorf("starting Milo health check: %w", err)
			}
			if err := mgr.AddHealthzCheck("milo", milo.Check); err != nil {
				return fmt.Errorf("setting up Milo health check: %w", err)
			}
			if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
				return fmt.Errorf("setting up ready check: %w", err)
			}

			setupLog.Info("starting manager")
			if err := mgr.Start(ctx); err != nil {
				return fmt.Errorf("running manager: %w", err)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	cmd.Flags().BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	cmd.Flags().StringVar(&leaderElectionNamespace, "leader-elect-namespace", "", "The namespace to use for leader election.")
	cmd.Flags().StringVar(&serverConfigFile, "server-config", "", "Path to the server config file.")
	cmd.Flags().StringVar(&stripeAPIKeyFile, "stripe-api-key-file", "",
		"Path to the API key of the Stripe account OpenMeter invoices in, used to link each Invoice to its Stripe page "+
			"(status.documentUri). Required when OpenMeter is configured.")

	// zap.Options.BindFlags accepts *flag.FlagSet (stdlib). Bridge via pflag's
	// AddGoFlagSet so the zap flags are surfaced on the cobra command.
	zapFlags := flag.NewFlagSet("zap", flag.ContinueOnError)
	opts.BindFlags(zapFlags)
	cmd.Flags().AddGoFlagSet(zapFlags)

	return cmd
}

// newInvoiceWriter is the invoice writer cfg configures, or nil when it's
// off.
func newInvoiceWriter(cfg *config.InvoiceWriterConfig) (*controller.InvoiceWriter, error) {
	if cfg == nil {
		return nil, nil
	}
	w := &controller.InvoiceWriter{AppName: cfg.App()}
	if cfg.AccountSelector != nil {
		selector, err := metav1.LabelSelectorAsSelector(cfg.AccountSelector)
		if err != nil {
			return nil, fmt.Errorf("invoiceWriter.accountSelector: %w", err)
		}
		w.Selector = selector
	}
	ctrl.Log.WithName("setup").Info("invoice writer on", "app", w.AppName, "accounts", cfg.AccountSelector)
	return w, nil
}
