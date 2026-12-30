# Installation

Install Kuberhealthy v3 using the [official Helm chart installation guide](https://github.com/kuberhealthy/kuberhealthy-helm#install-from-the-helm-repository). The chart README also covers upgrades, service settings, and Prometheus scraping.

After installation, run `kubectl -n kuberhealthy get healthchecks` to list checks in the `kuberhealthy` namespace. See [Apply a sample HealthCheck](https://github.com/kuberhealthy/kuberhealthy/blob/main/docs/QUICKSTART.MD#apply-a-sample-healthcheck) for an example and instructions for viewing its status.

To configure the controller, see the [configuration guide](CONFIGURATION.md).
