# Configuration

Kuberhealthy v3 configures the controller through environment variables. For a released controller image, open `docs/FLAGS.md` at the Git tag that matches your running image tag to find supported variables and their defaults. For example, Helm chart 1.2.1 defaults to app version `v3.0.5`. See the [v3.0.5 environment variable reference](https://github.com/kuberhealthy/kuberhealthy/blob/v3.0.5/docs/FLAGS.md) for that version.

See the [environment variable reference on `main`](https://github.com/kuberhealthy/kuberhealthy/blob/main/docs/FLAGS.md) for current development.

For Helm installations, set controller environment variables under `deployment.env` in your values file. See the [Helm chart settings](https://github.com/kuberhealthy/kuberhealthy-helm#common-settings).

Define individual checks in `HealthCheck` resources. See the [check creation guide](https://github.com/kuberhealthy/kuberhealthy/blob/main/docs/CHECK_CREATION.md) for check settings and checker pod environment variables.
