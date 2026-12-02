# Go Cluster

Учебный кластер приложений без контейнеризации и базы данных. Один бинарный файл запускается в трёх режимах:

- `controller` — service discovery, health-check, reverse proxy, балансировка и reconciliation;
- `agent` — запуск и остановка дочерних реплик на хосте;
- `workload` — демонстрационный сервис полезной нагрузки.

## Сборка

```bash
go build -o go-cluster ./
export CLUSTER_TOKEN='change-this-to-a-long-random-secret'
```

Требуется Go 1.22 или новее. Для Windows замените `./go-cluster` на `go-cluster.exe`.

## Локальная демонстрация

В отдельных терминалах:

```bash
CLUSTER_TOKEN=change-this-to-a-long-random-secret ./go-cluster agent -listen 127.0.0.1:9101 -host 127.0.0.1
CLUSTER_TOKEN=change-this-to-a-long-random-secret ./go-cluster agent -listen 127.0.0.1:9102 -host 127.0.0.1
CLUSTER_TOKEN=change-this-to-a-long-random-secret ./go-cluster controller -listen 127.0.0.1:8080 -nodes http://127.0.0.1:9101,http://127.0.0.1:9102 -replicas 2 -min 1 -max 6
```

Запросы к контроллеру:

```bash
curl -H 'Authorization: Bearer change-this-to-a-long-random-secret' http://127.0.0.1:8080/status
curl -X POST -H 'Authorization: Bearer change-this-to-a-long-random-secret' -H 'Content-Type: application/json' -d '{"replicas":4}' http://127.0.0.1:8080/scale
curl -X POST -H 'Authorization: Bearer change-this-to-a-long-random-secret' -H 'Content-Type: application/json' -d '{"url":"http://127.0.0.1:9103"}' http://127.0.0.1:8080/nodes
curl http://127.0.0.1:8080/
```

Остановка агента или дочернего workload приводит к изменению `/status`; reconciliation запускается каждые 2 секунды и восстанавливает желаемое количество реплик на доступных узлах. Алгоритм выбирает наименее загруженную ноду при добавлении и наиболее загруженную при удалении.

Для демонстрации ручного масштабирования добавьте контроллеру `-auto=false`: иначе при отсутствии запросов автоматический масштабировщик будет постепенно снижать желаемое число реплик. В автоматическом режиме каждые 15 секунд при количестве одновременно выполняемых запросов выше двух на реплику целевое число увеличивается на единицу; при отсутствии активных запросов — уменьшается на единицу до `-min`. Длительность обработки одного запроса задаёт `-delay` в миллисекундах.

## Развёртывание на VDS/bare-metal

Скопируйте один бинарный файл и unit-файлы из `deploy/systemd/`. На каждом хосте запускается агент. На одном выделенном хосте запускается контроллер. Агент слушает только внутренний адрес или loopback; наружу публикуется только контроллер через firewall/reverse proxy.

```bash
sudo install -m 0755 go-cluster /usr/local/bin/go-cluster
sudo install -m 0644 deploy/systemd/go-cluster-agent.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now go-cluster-agent
```

В production задайте `CLUSTER_TOKEN` через защищённый `EnvironmentFile`, замените адреса и ограничьте firewall: контроллеру разрешены TCP-порты агентов во внутренней сети, агентам запрещён вход из внешней сети. Для TLS поставьте контроллер за nginx/Caddy либо добавьте mTLS на внутренний контур. Если нагрузка должна быть доступна только через контроллер, разрешите порт динамических workload-процессов только с IP контроллера.

## Ограничения демонстрационного решения

Карта состояния контроллера хранится в памяти и теряется при его перезапуске; для production нужны внешний механизм консенсуса/хранилище состояния и взаимная аутентификация. Контроллер — единая точка отказа. Состояние реплики основано на наличии процесса, а не HTTP health-check: зависший процесс не обнаруживается. При разрыве связи с живым узлом возможны временные лишние реплики; автономный перезапуск агента не восстанавливает реестр его ранее запущенных процессов. Масштабирование по `active_requests` является демонстрационным сигналом. Это учебный прототип, а не готовая production-система.
