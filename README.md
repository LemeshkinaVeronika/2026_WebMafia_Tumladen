# Tumladen (Backend)

Tumladen - онлайн-платформа для игры в настольные игры.

Backend построен на Go, PostgreSQL, Kafka, Redis, MinIO и Centrifuge. Redis используется
для одноразовых WebSocket-тикетов, межрепличной доставки realtime-событий,
distributed presence и сериализации игровых действий на уровне комнаты.
Результат матча сохраняется вместе с событием `match.finished.v1` по паттерну
Transactional Outbox. Отдельный worker публикует события в Kafka, а идемпотентный
consumer асинхронно обновляет статистику игроков и разблокирует достижения.

Таймеры ходов восстанавливаются из PostgreSQL при запуске сервера и затем каждые
5 секунд (`MATCH_TIMER_RECOVERY_INTERVAL`, положительная длительность Go, например
`5s`). Проверка читает компактные снимки активных матчей страницами по 100 записей,
сохраняет исходный дедлайн и повторяет попытку после временной ошибки. Подключение
игроков для восстановления не требуется. Локальные таймеры отвечают за точное
срабатывание; проверка БД страхует их после рестарта или сбоя.

## Команда проекта

- [Артем Голубев](https://github.com/Xyzdat)
- [Дмитрий Дорофеев](https://github.com/poopaapopa)
- [Вероника Лемешкина](https://github.com/LemeshkinaVeronika)

## Связанные проекты

- **Frontend-часть:** [Tumladen Frontend](https://github.com/poopaapopa/Tumladen-Frontend)

## Запуск проекта

Для локального запуска необходимы Docker, Docker Compose и `make`. 

```bash
git clone https://github.com/LemeshkinaVeronika/2026_WebMafia_Tumladan.git
cd 2026_WebMafia_Tumladan

docker network inspect tumladan_net >/dev/null 2>&1 || docker network create tumladan_net

make docker-build
make docker-up
```

Состояние контейнеров и логи можно проверить командами:

```bash
docker compose ps
make docker-logs
```

MinIO API доступен на `localhost:9000`, web-консоль — на
`http://localhost:9001`, Kafka — на `localhost:9092`.

Для остановки или удаления контейнеров локального окружения:

```bash
make docker-stop
make docker-down
```

## Реализация
- [Ссылка на deploy](http://87.239.104.134:8080/)

## Тесты

```sh
go test ./...
go vet ./...
```

Для интеграционных проверок истории профиля, архивации комнат и параллельных
изменений настроек и восстановления таймеров задайте адрес отдельной тестовой
PostgreSQL. Тесты создают собственные схемы, применяют миграции и удаляют схемы
после завершения; нужны
права `CREATE SCHEMA`.

```sh
export ROOM_HISTORY_TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/tumladen_test?sslmode=disable'
export USER_HISTORY_TEST_DATABASE_URL="$ROOM_HISTORY_TEST_DATABASE_URL"
export MATCH_TIMER_TEST_DATABASE_URL="$ROOM_HISTORY_TEST_DATABASE_URL"
export REDIS_TEST_URL='redis://localhost:6379/15'
go test ./...
```

CI поднимает тестовые PostgreSQL и Redis и выполняет эти проверки автоматически.
