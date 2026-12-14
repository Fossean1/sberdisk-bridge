[English](backup.md) | **Русский**

# Шифрованное одностороннее резервное копирование в СберДиск

Это руководство по эксплуатации форка. Аудит, ограничения и вердикт —
в [audit-2026-12.ru.md](audit-2026-12.ru.md).

Цель: внешний HDD — источник истины, СберДиск — шифрованное зеркало, второе
зарубежное облако позже станет ещё одним независимым зеркалом. Направление
всегда HDD -> облако. Обратно ничего не скачивается, кроме восстановления по
запросу.

## Компоненты

- rclone-sberdisk: обычный rclone со встроенным backend СберДиска, собранный из
  этого форка.
- rclone crypt: шифрование содержимого и имён, отдельный пароль.
- scripts/rclone-sberdisk: изолирует конфиг и кеш, берёт cookie из Keychain.
- scripts/sberdisk-session: кладёт cookie сессии в Keychain macOS.
- scripts/backup-sync: проверяет UUID/маркер/блокировку, затем запускает
  rclone sync с --update, --backup-dir и --max-delete.

## Сборка

Нужны Go 1.26 или новее и Xcode command line tools. Обычный rclone из Homebrew
не трогаем.

~~~sh
make test
cd rclone && go build -trimpath -o ../bin/rclone-sberdisk ./cmd/rclone-sberdisk
cd .. && ./bin/rclone-sberdisk version
~~~

Имя rclone-sberdisk выбрано намеренно: это отдельный исполняемый файл, он не
заменяет /opt/homebrew/bin/rclone.

## Сессия

Сессия — это заголовок Cookie браузера для apigw.sberdisk.ru. Это не одна
пара: после входа браузер отправляет несколько cookie (api_session на хосте
apigw, Authorization на родительском домене и аналитические). Сохранение
только одной пары (например, только Authorization) даёт
401 InvalidAuthorization. Пароля и обновления нет.

Предпочтительный вход (без DevTools):

~~~sh
go build -o bin/sberdisk-session ./cmd/sberdisk-session
./scripts/sberdisk-session browser-login   # выделенный headed-профиль браузера;
                                           # войдите сами (Сбер ID / email, MFA)
./scripts/sberdisk-session verify          # read-only проверка по API
~~~

browser-login открывает выделенный персистентный профиль Chromium
(~/.local/share/sberdisk-bridge-browser, права 0700) через playwright-cli,
ждёт страницу после входа, извлекает заголовок Cookie, который браузер
отправил бы на apigw.sberdisk.ru, в живой сессии (cookie Authorization —
сессионная и умирает при закрытии браузера, поэтому извлечение раньше
закрытия), передаёт pipe в bin/sberdisk-session store, который проверяет его
по живому API и только затем пишет элемент Keychain
(sberdisk-bridge / session-cookie). Неудачная проверка сохраняет предыдущую
сессию. Значения cookie не печатаются и не журналируются (только имена и
длины); кратковременный файл состояния браузера с правами 0600 уничтожается
при выходе.

Ручной запасной путь: войти на https://files.sberdisk.ru, DevTools -> Network
-> любой запрос к apigw.sberdisk.ru -> скопировать значение Cookie **целиком**,
затем scripts/sberdisk-session login и вставить в скрытый ввод. Проверка та же.

Команды: status (сохранено? только имена/длины), verify (read-only проверка;
exit 1 = недействительна/истекла, 2 = ограниченна по частоте), logout. Когда
сессия истекает, rclone падает с HTTP 401/403: повторно browser-login.
Плановая задача должна остановиться и сообщить, а не повторять бесконечно.
## Изолированный конфиг

Держите конфиг форка отдельно от ~/.config/rclone/rclone.conf:

~~~sh
mkdir -p ~/.config/rclone-sberdisk
chmod 700 ~/.config/rclone-sberdisk
cat > ~/.config/rclone-sberdisk/rclone.conf <<'EOF'
[sberdisk]
type = sberdisk
use_upload_time = true

[sbercrypt]
type = crypt
remote = sberdisk:mirror
filename_encryption = standard
directory_name_encryption = true
EOF
chmod 600 ~/.config/rclone-sberdisk/rclone.conf
~~~

Затем интерактивно задайте пароль crypt (он записывается obscured, ввод не
эхо):

~~~sh
./scripts/rclone-sberdisk config password sbercrypt
~~~

use_upload_time = true обязателен. Он заставляет rclone сравнивать локальный
mtime со временем загрузки. Без него rclone сравнивает только размеры и
пропускает правки того же размера. Обёртка не добавляет cookie в этот файл: она
подставляет RCLONE_CONFIG_SBERDISK_COOKIE дочернему процессу.

Проверьте сессию и remote, не печатая cookie:

~~~sh
./scripts/rclone-sberdisk about sbercrypt:
./scripts/rclone-sberdisk lsd sbercrypt:
~~~

Первый запуск создаст шифрованный корень (sberdisk:mirror), если его нет.

## Первая копия

Создайте на HDD файл-маркер, запишите его ID и UUID тома. Это защита от чужого
или пустого диска в роли источника:

~~~sh
uuid=$(diskutil info -plist /Volumes/Backup | plutil -extract VolumeUUID raw -o - -)
marker=$(openssl rand -hex 16)
printf '%s\n' "$marker" > /Volumes/Backup/.sberdisk-backup-root
printf 'UUID=%s\nMARKER=%s\n' "$uuid" "$marker"
~~~

Храните эти два значения вне HDD (например, в менеджере паролей).

Всегда сначала dry-run:

~~~sh
export SBERDISK_SOURCE=/Volumes/Backup
export SBERDISK_HDD_UUID='...'
export SBERDISK_MARKER_ID='...'
export SBERDISK_REMOTE=sbercrypt:mirror
DRY_RUN=1 ./scripts/backup-sync
~~~

Затем запустите без DRY_RUN. Скрипт откажется работать, если источник — /,
домашний каталог, симлинк, без маркера, с другим маркером или UUID, или если
другой запуск держит блокировку. Журнал пишется в
~/Library/Logs/sberdisk-bridge/backup.log с правами 0600.

Фактическая команда эквивалентна:

~~~sh
rclone-sberdisk sync /Volumes/Backup sbercrypt:mirror \
  --update --backup-dir sbercrypt:mirror-versions/2026-12-13T010203 \
  --max-delete 100 --create-empty-src-dirs --transfers 4 --checkers 4
~~~

Не опускайте --update. Не используйте обычный sync с use_upload_time: каждый
файл покажется изменённым, потому что время загрузки новее локального mtime.

После успешной синхронизации скрипт делает недавний проход: rclone copy с
--ignore-times и --max-age, равным времени с начала прошлого запуска. Это ловит
файл, изменённый во время сканирования уже после его загрузки, чей mtime
попадает в секундную точность времени загрузки и который --update иначе
пропустил бы навсегда. Прошлое содержимое такого файла уходит в
<backup-dir>/recent. Время старта хранится в
~/.local/state/sberdisk-bridge/last-sync-start. SBERDISK_RECENT_PASS=0
отключает проход, если вы принимаете этот крайний случай. Проход может один раз
повторно загрузить файлы, изменённые во время прошлого сканирования; он ничего
не удаляет.

## История версий и восстановление

--backup-dir хранит заменённые и удалённые объекты в датированной папке на том
же crypt remote. Backend переносит их на сервере, без повторной загрузки.
Корзина сервиса тоже хранит объекты 30 дней, но это не замена датированной
истории.

Восстановить один файл:

~~~sh
./scripts/rclone-sberdisk copy sbercrypt:mirror/photos/2026/a.jpg ./restore/
~~~

Восстановить предыдущую версию:

~~~sh
./scripts/rclone-sberdisk copy \
  sbercrypt:mirror-versions/2026-12-12T020000/photos/2026/a.jpg ./restore/
~~~

Проверить результат:

~~~sh
shasum -a 256 ./restore/a.jpg
~~~

Серверного хеша нет. Полная проверка восстановления — скачать файлы и сравнить
SHA-256; rclone check --size-only сравнивает только размеры и не является
проверкой целостности.

## Пустые каталоги, фильтры и второе облако

--create-empty-src-dirs сохраняет пустые каталоги; backend их поддерживает, crypt
пропускает. Системные метаданные скрипт исключает (.DS_Store, ._*, .Trashes,
.Spotlight-V100, .fseventsd, $RECYCLE.BIN, System Volume Information).

Второе облако — ещё один crypt remote поверх другого backend. Направьте на него
второй sync с тем же источником, своим паролем и своей историей. У двух облаков
не должно быть общего пароля crypt или общего конфига.

## Известные ограничения

- Загрузка без возобновления: прерванный большой файл начинается заново. Сервис
  резервирует путь на несколько минут, поэтому backend использует временное имя;
  повтор безопасен, но не инкрементален.
- Хешей нет, поэтому sync и check опираются на размер/mtime. use_upload_time и
  --update ловят обычные правки; недавний проход обёртки закрывает окно
  секунды, но правку, которая намеренно сохраняет старый mtime, всё равно
  пропустит.
- Ограничение 4 запроса/секунду; первичная загрузка десятков тысяч файлов идёт
  часами. Запускайте на ночь и не поднимайте лимит без измерений.
- API недокументирован и может измениться; проект alpha. Держите форк и
  тестируйте после каждого обновления upstream.
- Сервис отвергает часть пунктуации и может временно заблокировать клиент за
  необычные имена. Имена crypt безопасны; обычный remote — не место для ручных
  имён.
- Cookie — сессия с полным доступом. Не используйте --dump headers, config show
  и подробные журналы запросов с реальной сессией.

## Живой приёмочный чек-лист

Только на уникальном тестовом корне и только с синтетическими данными. Полный
список — в аудите. Минимум, чтобы считать схему готовой к эксплуатации:

1. about, ls, mkdir, upload, download, rename, move, delete.
2. Crypt: вложенные имена, шифрованные имена на обычном remote, восстановление,
   SHA-256.
3. Sync: первая, без изменений, добавление, правка того же размера,
   переименование, перемещение, удаление, восстановление, лишний файл в облаке,
   пустой каталог.
4. --backup-dir: версии при правке и удалении, восстановление и расшифровка.
5. Прервать большую загрузку, повторить, сравнить SHA-256.
6. Истечь сессией и убедиться, что ошибка понятна.
7. 100 / 1 000 / 10 000 файлов и один большой файл с согласия пользователя на
   место и трафик; записать время, RSS и временное место на диске.