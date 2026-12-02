# Установка systemd

```bash
sudo useradd --system --home /var/lib/go-cluster --shell /usr/sbin/nologin go-cluster
sudo install -d -o go-cluster -g go-cluster /etc/go-cluster /var/lib/go-cluster
sudo install -m 0755 go-cluster /usr/local/bin/go-cluster
```

На каждой машине скорректируйте `-host` в `go-cluster-agent.service`, указав её доступный контроллеру внутренний IP-адрес. На машине контроллера установите оба unit-файла, на остальных — unit агента.

`agent.env` должен содержать:

```text
CLUSTER_TOKEN=длинный-общий-секрет
```

`controller.env` должен содержать `CLUSTER_TOKEN`, `CLUSTER_NODES` (например `http://10.0.0.11:9101,http://10.0.0.12:9101`), `CLUSTER_REPLICAS`, `CLUSTER_MIN`, `CLUSTER_MAX`. Значения в unit передаются как параметры systemd; при необходимости зафиксируйте их непосредственно в `ExecStart` для вашей инфраструктуры.

Пример:

```text
CLUSTER_TOKEN=change-this-to-a-long-random-secret
CLUSTER_NODES=http://10.0.0.11:9101,http://10.0.0.12:9101
CLUSTER_REPLICAS=2
CLUSTER_MIN=1
CLUSTER_MAX=6
```

Защитите файлы с секретами и запустите службу:

```bash
sudo chown root:root /etc/go-cluster/*.env
sudo chmod 600 /etc/go-cluster/*.env
sudo install -m 0644 deploy/systemd/go-cluster-agent.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now go-cluster-agent
sudo systemctl status go-cluster-agent
```

На контроллере дополнительно установите `go-cluster-controller.service` и включите его через `systemctl enable --now go-cluster-controller`. Используйте приватную сеть между узлами и ограничьте вход firewall-ом.
