# WG Endpoint Manager для Jetson

**Watchdog запускает WireGuard при включении Jetson и восстанавливает связь после обрыва.** Если `wg0` исчезнет, менеджер снова запросит его запуск. При подтверждённой потере маршрута к серверу менеджер пробует доступные IPv4 и IPv6 без перезапуска туннеля. События на других интерфейсах сами по себе не меняют Endpoint.

## Новый Jetson с нуля (модуль WG + пакеты + менеджер)

Отдельная команда для чистого Jetson без установленного WireGuard. Она ставит `wireguard-tools`, `resolvconf`, при необходимости собирает и загружает модуль ядра `wireguard`, включает `NetworkManager-wait-online`, настраивает синхронизацию времени через IPv6 и IPv4 и устанавливает `wg-endpoint-manager`

```bash
setup=$(wget -nv -O- https://raw.githubusercontent.com/grablya95/jetson-wg-manager/main/setup-jetson.sh) && sh -c "$setup"
```

Или через `curl`

```bash
setup=$(curl -fsSL https://raw.githubusercontent.com/grablya95/jetson-wg-manager/main/setup-jetson.sh) && sh -c "$setup"
```

Если `/etc/wireguard/wg0.conf` ещё нет, после установки останется только добавить конфиг и запустить службу

```bash
sudo nano /etc/wireguard/wg0.conf
sudo chmod 600 /etc/wireguard/wg0.conf
sudo systemctl start wg-endpoint-manager
```

<details>
<summary>Если конфиг wg0.conf уже лежит файлом на Jetson</summary>

```bash
setup=$(wget -nv -O- https://raw.githubusercontent.com/grablya95/jetson-wg-manager/main/setup-jetson.sh) && sh -c "$setup" -- --config /path/to/wg0.conf
```

</details>

Если `wg0.conf` уже существует, одинаковый файл остаётся на месте. Для замены отличающегося файла нужны остановленный `wg0` и явный флаг `--replace-config` вместе с `--config`. Скрипт сохранит резервную копию в `/etc/wireguard/wg0.conf.backup.*`. Для обновления работающего менеджера используйте `install.sh` ниже.

## Синхронизация времени на уже настроенном Jetson

Если часы после выключения питания отстают, сервер WireGuard может отклонять новые рукопожатия. На Jetson с `systemd-timesyncd` выполните команду один раз. Она обновляет только настройки времени. Установщик `install.sh` сам их не меняет.

```bash
setup=$(curl -fsSL https://raw.githubusercontent.com/grablya95/jetson-wg-manager/main/setup-jetson.sh) && sh -c "$setup" -- --time-only
```

При установке с нуля через `setup-jetson.sh` этот шаг уже включён. Файл `/etc/systemd/timesyncd.conf.d/60-dual-stack-ntp.conf` задаёт основной список [серверов Cloudflare](https://developers.cloudflare.com/time-services/ntp/usage/) без обращения к DNS. Служба пробует адреса по очереди через UDP 123. Нужен доступ хотя бы к одному из них.

```ini
[Time]
NTP=
NTP=2606:4700:f1::1 162.159.200.1 2606:4700:f1::123 162.159.200.123
```

Пустая строка `NTP=` сбрасывает основной список из более ранних файлов. Если вы используете собственный NTP, проверьте эти настройки перед запуском. Скрипт сохраняет прежний стандартный файл с тремя адресами в `60-dual-stack-ntp.conf.pre-update`. При другом содержимом этого файла или активной альтернативной службе времени скрипт пропустит настройку и сообщит об этом.

Проверьте результат после появления интернета.

```bash
timedatectl status
journalctl -b -u systemd-timesyncd --no-pager -n 10
sudo wg show wg0 latest-handshakes
```

Проверьте, что часы синхронизированы и в журнале есть ответ сервера времени. При недоступности UDP 123 служба может работать без синхронизации.

## Установка или обновление менеджера (когда WireGuard уже есть)

Нужен Jetson с Linux ARM64, systemd и уже настроенным `/etc/wireguard/wg0.conf`. Оставьте WireGuard на месте. Go на Jetson не нужен.

Команда одинакова для установки и обновления. Откройте терминал на Jetson и выполните одну команду из домашнего каталога

```bash
installer=$(wget -nv -O- https://raw.githubusercontent.com/grablya95/jetson-wg-manager/main/install.sh) && sh -c "$installer"
```

Если вместо `wget` установлен `curl`, используйте

```bash
installer=$(curl -fsSL https://raw.githubusercontent.com/grablya95/jetson-wg-manager/main/install.sh) && sh -c "$installer"
```

[Установщик](install.sh) скачает [бинарник ARM64](dist/wg-endpoint-manager-arm64) размером 4,3 МиБ, сверит [SHA-256](dist/SHA256SUMS) и запросит `sudo`. При несовпадении контрольной суммы установка остановится.

<details>
<summary>Если на Jetson нет интернета</summary>

Скачайте оба файла на другом компьютере и перенесите в одну папку на Jetson. Откройте эту папку в терминале и выполните

```bash
sha256sum -c SHA256SUMS && chmod +x wg-endpoint-manager-arm64 && sudo ./wg-endpoint-manager-arm64 -install
```

</details>

Установщик включит автозапуск и сразу запустит менеджер. Работающий `wg0` не перезапускается. Если он выключен, systemd запросит запуск `wg-quick@wg0`.

При обновлении со старой штатной службы установщик сохранит её в `/etc/systemd/system/wg-endpoint-manager.service.pre-upgrade`. Если вы правили сам файл службы, обновление остановится до замены бинарника. Отдельные файлы в `.service.d` сохраняются.

Обновление сохранит кэш и исходный `wg0.conf`. Прежний стандартный конфиг менеджера с `startup_only: true` сохранится в `/etc/wg-endpoint-manager/config.yaml.pre-watchdog`. Вместо него установится конфигурация watchdog. Если вы редактировали старый конфиг, следуйте [инструкции по переходу](ADVANCED.md).

## Как проверить

```bash
sudo wg show wg0
systemctl status wg-endpoint-manager --no-pager
```

- `latest handshake` показывает время последнего рукопожатия. Строка `endpoint` показывает выбранный адрес.
- `active (running)` означает, что watchdog запущен и продолжает проверять туннель.
- `active (exited)` после сообщения `connected` означает, что включён старый однократный режим. В режиме watchdog ожидается `active (running)`.

Если соединения нет, посмотрите последние сообщения

```bash
sudo journalctl -u wg-endpoint-manager -b -n 20 --no-pager
```

## Настройки

Установщик создаёт файл `/etc/wg-endpoint-manager/config.yaml`

```yaml
wireguard_config: /etc/wireguard/wg0.conf
mode: watchdog
check_interval: 30s
failure_timeout: 180s
use_stale_cache: true
```

- Менеджер проверяет рабочий туннель каждые 30 секунд. Если 180 секунд нет нового рукопожатия или роста входящего трафика, он перебирает доступные адреса. При первом подключении не ждёт все 180 секунд. Потерю маршрута подтверждает повторной проверкой через 2 секунды, если есть альтернатива. При смене пути к серверу применяется [ускоренная проверка](ADVANCED.md).
- Выключенный или отсутствующий `wg0` восстанавливается отдельно. Попытки запуска повторяются каждые 30 секунд. Если планируете остановить VPN вручную, **сначала остановите менеджер** командой `sudo systemctl stop wg-endpoint-manager`.
- Используйте домен и порт в `Endpoint`. Обе записи DNS должны вести на один сервер. Если указан только IP, добавьте второй адрес в `fallback_ips`. При выключенном PersistentKeepalive менеджер задаёт для этого пира 25 секунд в работающем интерфейсе. Любое заданное ненулевое значение сохраняется.

## Если DNS недоступен

Менеджер сохраняет ответы A и AAAA отдельно. Для просмотра выполните

```bash
sudo cat /var/lib/wg-endpoint-manager/dns-cache.yaml
```

При следующей загрузке адреса доступны и службе `wg-quick@wg0`. Watchdog может повторно использовать их после 24 часов. Без кэша, числового Endpoint или известных резервных адресов для самого первого подключения нужен DNS. При полном отсутствии интернета попытки продолжатся до появления доступного маршрута и сервера.

[Дополнительные настройки, удаление и сборка](ADVANCED.md)
