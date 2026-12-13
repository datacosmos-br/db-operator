# DB Operator

This operator lets you manage databases in a Kubernetes native way, even if they are not deployed to Kubernetes

## Features

DB Operator provides following features:

* Management of **MySQL** and **PostgreSQL** databases in the same way
* Create/Delete databases on the database server running outside/inside Kubernetes by creating `Database` custom resource;
* Create/Delete users on the database server running outside/inside Kubernetes by creating `DbUser` custom resource;
* Creating of custom connection strings using **GO templates**

## Documentation

* [Get Started](./documentation/docs/index.md)
* [Configure instances](./documentation/docs/dbinstances.md)
* [Manage databases](./documentation/docs/database.md)
* [Manage users](./documentation/docs/dbuser.md)
* [A deeper look at templates](./documentation/docs/templates.md)

## Quickstart

### To install DB Operator with helm

```
helm repo add db-operator https://db-operator.github.io/charts/
helm install --name my-release db-operator/db-operator
```

To see more options of helm values, [see the chart repo]([https://github.com/db-operator/charts/tree/main/charts/db-operator])

## Contributing

Contributions are welcome! Please read the
[Contributing Guidelines](CONTRIBUTING.md)
before submitting a pull request.

## Datacosmos Fork

This fork adds the following capabilities on top of upstream `db-operator/db-operator`:

- **ClickHouse engine support** — full RBAC, ON CLUSTER DDL, Replicated engine, quotas, settings profiles, host restrictions, and extra privilege grants.
- **PostgreSQL extras** — `owner`, `postInitSQL`, and `crossDatabaseGrants` in the `Database` CR.
- **Operational fixes** — MySQL user SQL host-part fix, CronJob `APIVersion` fix, Postgres/MySQL query timeouts, work-queue starvation prevention, and ArgoCD-compatible ownership tracking.
- **Release pipeline** — multi-arch container images signed with Cosign, published to GHCR on `*-dc*` tags.

Upstream sync is performed weekly via the `upstream-sync` workflow; merges are reviewed manually.

Test infrastructure lives in `helmfile/`. The default environment keeps the current configurable database settings, including the Altinity multi-node cluster. Named `postgres`, `postgres_ssl`, `mariadb`, `mariadb_ssl` and `clickhouse` environments share those defaults. PostgreSQL client-certificate authentication remains configurable through `databases.postgres.ssl.clientCertificateAuth`; `postgres_ssl` uses password authentication over TLS for the upstream controller tests.

The optional PostgreSQL simulators remain available through `POSTGRES_SIMULATE_AZ=true` or `POSTGRES_SIMULATE_AWS=true`. They reuse the scripts in `test/scripts/`. Set `monitoring.installed`, `minio.installed` and `e2e` with Helmfile state values to enable the monitoring stack, backup test storage and test-data ConfigMap.

The `clickhouse_altinity` environment restores the single-node ClickHouseInstallation alongside the existing standalone `clickhouse` environment. It uses the historical `dbo_admin` user and `single` cluster defaults and honors `CLICKHOUSE_USER`, `CLICKHOUSE_PASSWORD`, `CLICKHOUSE_CLUSTER` and `CLICKHOUSE_VERSION` overrides. Run `task helmfile:apply ENV=clickhouse_altinity`, then `task test:clickhouse-altinity-wait test:clickhouse-altinity`.
