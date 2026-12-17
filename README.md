# WG Endpoint Manager для Jetson

Помогает существующему WireGuard подключиться при включении Jetson. Сначала проверяет текущий адрес сервера. Если рукопожатия нет, пробует другие адреса IPv4 и IPv6. **После успешного подключения программа завершается до следующей загрузки.**

## Установка

Нужен Jetson с Linux ARM64, systemd и уже настроенным `/etc/wireguard/wg0.conf`. Оставьте WireGuard на месте. Go на Jetson не нужен.

Откройте терминал на Jetson и выполните одну команду из домашнего каталога

```bash
installer=$(wget -nv -O- https://raw.githubusercontent.com/grablya95/wg-endpoint-manager/main/install.sh) && sh -c "$installer"
```

Если вместо `wget` установлен `curl`, используйте

```bash
installer=$(curl -fsSL https://raw.githubusercontent.com/grablya95/wg-endpoint-manager/main/install.sh) && sh -c "$installer"
```

[Установщик](install.sh) скачает [бинарник ARM64](dist/wg-endpoint-manager-arm64) размером 4,2 МиБ, сверит [SHA-256](dist/SHA256SUMS) и запросит `sudo`. При несовпадении контрольной суммы установка остановится.

<details>
<summary>Если на Jetson нет интернета</summary>

Скачайте оба файла на другом компьютере и перенесите в одну папку на Jetson. Откройте эту папку в терминале и выполните

```bash
sha256sum -c SHA256SUMS && chmod +x wg-endpoint-manager-arm64 && sudo ./wg-endpoint-manager-arm64 -install
```

</details>

Установщик включит автозапуск и сразу запустит менеджер. Работающий `wg0` не перезапускается. Если он выключен, systemd запросит запуск `wg-quick@wg0`.

## Как проверить

```bash
sudo wg show wg0
systemctl status wg-endpoint-manager --no-pager
```

- `latest handshake` показывает время последнего рукопожатия. Строка `endpoint` показывает выбранный адрес.
- `active (running)` означает, что менеджер ещё работает.
- `active (exited)` после сообщения `connected` означает, что менеджер завершился. WireGuard продолжает работать.

Если соединения нет, посмотрите последние сообщения

```bash
sudo journalctl -u wg-endpoint-manager -b -n 20 --no-pager
```

## Настройки

Обычно менять ничего не нужно. В `/etc/wg-endpoint-manager/config.yaml` установщик создаст две настройки

```yaml
wireguard_config: /etc/wireguard/wg0.conf
startup_only: true
```

Для автоматического переключения нужен один пир с `Endpoint` в виде доменного имени и порта. Если указан только IP, второе семейство адресов узнать из него нельзя. Чтобы WireGuard начал обмен без пользовательского трафика, оставьте в секции `[Peer]` действующий `PersistentKeepalive`, например `21`.

Менеджер сохраняет публичные записи A и AAAA по отдельности на 24 часа. Посмотреть их можно так

```bash
sudo cat /var/lib/wg-endpoint-manager/dns-cache.yaml
```

При следующей загрузке сохранённые адреса будут доступны и службе `wg-quick@wg0`. На первой загрузке без кэша понадобится рабочий DNS. Менеджер не переписывает `wg0.conf` или системный `/etc/hosts`.

Если связь пропала уже после успешного старта, автоматического переключения не будет. Для повторной проверки вручную выполните

```bash
sudo systemctl restart wg-endpoint-manager
```

[Несколько пиров, ручная настройка, удаление и сборка](ADVANCED.md)
