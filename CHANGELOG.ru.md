[English](CHANGELOG.md) | **Русский**

# Журнал изменений

Изменения, заметные пользователю. Формат — [Keep a Changelog](https://keepachangelog.com/ru/1.1.0/), версии —
[семантическое версионирование](https://semver.org/lang/ru/) (0.x — может измениться всё). Заметки к выпускам на GitHub
собираются из названий и меток pull request'ов.

## [Не выпущено]

### Добавлено
- Go-команда `sberdisk-session` (`bin/sberdisk-session`): status/verify/store/login через `scripts/sberdisk-session`, с проверкой перед сохранением (неудачный кандидат не затирает сохранённую сессию), требованием формы `api_session` и процедурой `browser-login` (выделенный профиль Chromium на Playwright; заголовок извлекается в живой сессии и передаётся pipe верификатору; не печатается).
- Allowlist хостов для cookie сессии: URL API/загрузки/скачивания — только https на sberdisk.ru (loopback разрешён тестам), редиректы вне allowlist запрещены, cookie снимается при смене хоста, id сессий загрузки проверяются и маскируются в ошибках.
- Обработка ограничений в клиенте: `ErrRateLimited`, разбор `Retry-After` и ограниченные повторы GET с экспоненциальной задержкой и jitter (POST не повторяются; сессии загрузки не идемпотентны).
- Опция backend `list_page_size` (по умолчанию 100 — наблюдённое значение; большие требуют живой пробы) и опция клиента `WithListPageSize`.
- `scripts/live-matrix.sh`: матрица приёмочных испытаний на синтетических данных (отрепетирована на fake-сервисе; живой прогон ждёт валидный полный заголовок Cookie).
- `docs/vaultmirror-adr.ru.md`: архитектурное решение — будущий оркестратор VaultMirror владеет персистентным индексом контрольных сумм и состоянием по облакам; sberdisk-bridge остаётся транспортом (Issue #8).
- Отчёт о матрице испытаний `docs/live-matrix-2026-12-14.ru.md`: доказательства на fake-сервисе, что `--update` пропускает правки с сохранённым mtime (включая изменение размера), обычный sync перезагружает всё, потоковой загрузке известных размеров не нужен спулинг на SSD, и дизайн персистентного локального индекса контрольных сумм (issue #8, не реализован). Живые испытания СберДиска ждут сессию в Keychain.
- Опция rclone backend `use_upload_time` (по умолчанию выключена): время загрузки отдаётся как время изменения, поэтому `rclone sync --update` замечает файл, у которого изменилось содержимое, но не размер. Покрыто тестами обычного режима и crypt, включая `--backup-dir`.
- Аудит и руководство по шифрованному резервному копированию в `docs/audit-2026-12.ru.md` и `docs/backup.ru.md`, скрипты Keychain и изоляции `scripts/sberdisk-session`, `scripts/rclone-sberdisk` и `scripts/backup-sync`. Защищённая обёртка добавляет недавний проход, закрывающий секундное окно для правки во время сканирования.

### Исправлено
- Обработка размера страницы листинга при урезании `cnt` сервером (без молчаливого усечения в режиме увеличенной страницы), ограничение ожидания Retry-After двумя минутами, abuse-403 (коды временной блокировки) классифицируется как ограничение частоты, предел размера тела ответа (32 МиБ) для JSON-вызовов и страж числа страниц.
- Ужесточение восстановления перезаписи: маркеры временных объектов с namespace (~sdbak-/.sdpartial-), восстановление никогда не трогает папки, убираются и остатки .partial без расширения, имена из листинга сервиса валидируются.
- `scripts/sberdisk-session logout` также стирает выделенный профиль браузера; `scripts/backup-sync` проверяет `use_upload_time = true` у разрешённого sberdisk-remote перед синхронизацией.
- Безопасность перезаписи (issue #5): rclone backend теперь сначала переименовывает старую версию в сторону, публикует новую и только потом отправляет старую в корзину, восстанавливая её при сбое публикации; прерванная перезапись восстанавливается следующим Put. Детерминированные тесты с инъекцией сбоев покрывают откат и crash-recovery.
- Проверка путей (issue #6): `CleanPath` и `Rename` отклоняют сегменты `..` и их lookalike до очистки (ранее точный `..` проходил через `Rename`).
- `scripts/backup-sync` больше не накладывает rclone `--tpslimit` поверх лимитера запросов backend (двойной лимитер).
- Уязвимости зависимостей, достижимые из команды rclone: `github.com/pkg/sftp` v1.13.11 -> v1.13.13 (GO-2026-7077) и `golang.org/x/net` v0.62.0 -> v0.64.0 (GO-2026-7051).
- `scripts/rclone-sberdisk` теперь впрыскивает cookie из Keychain для remote с именем из `RCLONE_SBERDISK_COOKIE_REMOTE` (по умолчанию `sberdisk`), а не только для remote с именем буквально `sberdisk`.
- `scripts/sberdisk-session login` больше не спрашивает Cookie повторно: `security` читает свой запрос `-w` с `/dev/tty`, а не из переданного через pipe stdin, когда есть управляющий терминал, поэтому уже введённое значение игнорировалось, а сохранялось то, что печаталось на повторном запросе.

## [0.6.2] — 2026-11-28

### Добавлено
- MCP-сервер как Docker-образ `ghcr.io/sergio-zerg/sberdisk-mcp` (Linux amd64/arm64) с меткой для официального реестра MCP под именем `io.github.sergio-zerg/sberdisk-bridge`.

## [0.6.1] — 2026-11-28

Тег `v0.6.0` есть, но сборка его выпуска упала раньше, чем что-либо опубликовала (сбор лицензий зависимостей для трёх систем не мог перезаписать файлы «только для чтения»); 0.6.1 — тот же выпуск с исправлением.

### Добавлено
- Сборки для Linux, macOS и Windows (amd64, arm64): архивы `sberdisk`, `sberdisk-mcp` и `rclone-sberdisk` с контрольными суммами и лицензиями зависимостей; формулы Homebrew `sergio-zerg/tap/sberdisk` и `sergio-zerg/tap/rclone-sberdisk` для macOS.
- Перемещение и копирование на сервисе: `Client.Move`, `Client.Copy` в библиотеке; `Move`, `DirMove` и `Copy` на стороне сервиса в модуле rclone — перемещённые файлы не загружаются заново ([#18](https://github.com/sergio-zerg/sberdisk-bridge/pull/18)).
- Формы для ошибок и пожеланий на русском и английском ([#18](https://github.com/sergio-zerg/sberdisk-bridge/pull/18)).
- Ссылка на скачивание приложения для macOS в README и на сайте ([#17](https://github.com/sergio-zerg/sberdisk-bridge/pull/17)).
- Руководство для участников, журнал изменений, шаблон pull request'а, правила безопасности, лицензии зависимостей внутри приложения, сборка выпусков в CI ([#19](https://github.com/sergio-zerg/sberdisk-bridge/pull/19)).

## [0.5.1] — 2026-11-28

Первый публичный выпуск: приложение для macOS для скачивания (Apple Silicon и Intel, macOS 12+, не подписано Apple).

### Добавлено
- **Библиотека** `pkg/sberdisk`: список, сведения, скачивание, загрузка, создание папки, переименование, корзина, квота.
- **Утилита** `sberdisk`: about, ls, get, put, mkdir, trash.
- **MCP-сервер** `sberdisk-mcp` для ИИ-агентов: about, list, stat, read, upload, mkdir; корзина и переименование — по флагу ([#3](https://github.com/sergio-zerg/sberdisk-bridge/pull/3)); `-cookie-keyring` берёт сессию, сохранённую приложением ([#8](https://github.com/sergio-zerg/sberdisk-bridge/pull/8)).
- **Модуль rclone** и `rclone-sberdisk`: проходит `fstests` rclone, напрямую и через `crypt` ([#4](https://github.com/sergio-zerg/sberdisk-bridge/pull/4)).
- **Приложение в строке меню** `sberdisk-tray` (Wails v3): первая версия ([#7](https://github.com/sergio-zerg/sberdisk-bridge/pull/7)); диск как папка `~/SberDisk` ([#10](https://github.com/sergio-zerg/sberdisk-bridge/pull/10)); неподписанное приложение для macOS, запуск при входе, журнал ([#11](https://github.com/sergio-zerg/sberdisk-bridge/pull/11)); короткое меню со строкой загрузок ([#12](https://github.com/sergio-zerg/sberdisk-bridge/pull/12)); вход в окне приложения, сессия в Связке ключей.
- Сайт проекта на GitHub Pages на русском и английском ([#14](https://github.com/sergio-zerg/sberdisk-bridge/pull/14)); ссылка для поддержки проекта ([#16](https://github.com/sergio-zerg/sberdisk-bridge/pull/16)).

### Исправлено
- Совместимость с живым API: заголовок Origin, MIME-типы, имена, переименование, резервирование загрузки ([#5](https://github.com/sergio-zerg/sberdisk-bridge/pull/5)).
- rclone: удалённое в корзину скрыто, пока списки отстают ([#6](https://github.com/sergio-zerg/sberdisk-bridge/pull/6)).
- Приложение: занятый диск не отключается принудительно (это вешало Finder); пустая `~/SberDisk` не остаётся; кэш записи перенесён из `~/Library/Caches`, который чистят «чистильщики» ([#15](https://github.com/sergio-zerg/sberdisk-bridge/pull/15)).

[Не выпущено]: https://github.com/sergio-zerg/sberdisk-bridge/compare/v0.6.2...HEAD
[0.6.2]: https://github.com/sergio-zerg/sberdisk-bridge/releases/tag/v0.6.2
[0.6.1]: https://github.com/sergio-zerg/sberdisk-bridge/releases/tag/v0.6.1
[0.5.1]: https://github.com/sergio-zerg/sberdisk-bridge/releases/tag/v0.5.1