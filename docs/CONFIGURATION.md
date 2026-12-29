# Configuration

Kuberhealthy v3 configures the controller through environment variables. See the [v3 environment variable reference](https://github.com/kuberhealthy/kuberhealthy/blob/main/docs/FLAGS.md) for supported variables and their defaults.

For Helm installations, set controller environment variables under `deployment.env` in your values file. See the [Helm chart settings](https://github.com/kuberhealthy/kuberhealthy-helm#common-settings).

Define individual checks in `HealthCheck` resources. See the [check creation guide](https://github.com/kuberhealthy/kuberhealthy/blob/main/docs/CHECK_CREATION.md) for check settings and checker pod environment variables.
