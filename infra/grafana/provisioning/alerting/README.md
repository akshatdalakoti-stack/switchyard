# Grafana reads this folder at startup; nothing is provisioned here.
# Alert rules live in Prometheus (infra/prometheus/alerts.yml) and are
# delivered by Alertmanager (infra/alertmanager). Grafana shows Alertmanager's
# alerts and silences through the "Alertmanager" data source.
