# Despliegue

El binario único **AI Usage Monitor** (`cmd/server`) escucha por defecto en loopback (`127.0.0.1:8080`) y exige aprobar cada navegador desde la terminal de la máquina. Para exposición en Internet, publica el servicio tras un proxy HTTPS de borde y bloquea `/api/ingest` y `/api/agents/register` desde el exterior. Para uso doméstico o de oficina, también admite despliegue directo en red local (`--lan`, `bindAddr`, `allowLan`) con aprobación desde la terminal del servidor, y un modo opcional `local` sin aprobación restringido estrictamente a direcciones IP de red local (`AUTH_MODE=local` / `--local` / `--no-token`).

## Listener HTTPS para LAN

Configura `LAN_LISTEN_ADDR=0.0.0.0:8443` (o `lanListenAddr` en JSON) junto con el listener principal en loopback. El listener HTTPS permite consultar el panel, pero rechaza ingesta y hooks. Si necesitas un certificado propio, proporciona `TLS_CERT` y `TLS_KEY` juntos; si se omiten, el servidor genera un certificado autofirmado. Verifica su confianza desde el cliente y no expongas el listener a Internet.

## Compilación del binario único

```sh
cd web
npm ci
npm run build
cd ..
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/ai-usage-monitor ./cmd/server
sudo install -m 0755 bin/ai-usage-monitor /usr/local/bin/ai-usage-monitor
```

## Archivos y cuenta de servicio

La unidad [ops/systemd/ai-usage-monitor.service](../ops/systemd/ai-usage-monitor.service) utiliza estas ubicaciones convencionales:

| Ubicación                            | Contenido                                                                           |
| ------------------------------------ | ----------------------------------------------------------------------------------- |
| `/usr/local/bin/ai-usage-monitor`    | Binario Go puro (sin CGo) con los activos Svelte 5 embebidos.                       |
| `/etc/ai-usage-monitor/backend.json` | Configuración privada (`0640`, propietario `root:usage-monitor`).                   |
| `/var/lib/ai-usage-monitor`          | Base SQLite WAL (`usage.db`), `machine.key` (`0600`) y `pricing-cache.json` (`0600`). |
| `/srv/agent-logs`                    | Montajes opcionales de solo lectura hacia registros locales de agentes.             |

Ejemplo mínimo de `/etc/ai-usage-monitor/backend.json` para proxy HTTPS:

```json
{
  "origin": "https://usage.example.com",
  "allowedOrigins": ["https://panel.example.com"],
  "backendPort": 8080,
  "bindAddr": "127.0.0.1",
  "authMode": "approval",
  "allowLan": false,
  "db": "/var/lib/ai-usage-monitor/usage.db",
  "ingestKey": "<43-char-base64url-secret>",
  "pricingSyncEnabled": false,
  "pricingCachePath": "/var/lib/ai-usage-monitor/pricing-cache.json",
  "pricingSources": ["models.dev", "litellm", "openrouter"]
}
```

Genera secretos aleatorios de 256 bits en formato base64url (43 caracteres) para `ingestKey`/`gatewayKey`, por ejemplo con `openssl rand 32 | basenc --base64url | tr -d '='`.

Instalación de la unidad systemd:

```sh
sudo install -d -m 0750 -o root -g usage-monitor /etc/ai-usage-monitor
sudo install -d -m 0700 -o usage-monitor -g usage-monitor /var/lib/ai-usage-monitor
sudo install -m 0644 ops/systemd/ai-usage-monitor.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now ai-usage-monitor
```

## Proxy HTTPS (producción en Internet)

El backend rechaza de forma estricta cabeceras de reenvío forjadas (`X-Forwarded-*`, `X-Real-IP`, `Forwarded`, `Forwarded-*`, `Via`) con `403 Forbidden`. Configura el proxy HTTPS para eliminar esas cabeceras antes de reenviar hacia loopback y bloquear las rutas de ingesta local desde el exterior:

```nginx
location ~ ^/api/(ingest|agents/register)$ {
    return 404;
}

location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host 127.0.0.1:8080;
    proxy_set_header X-Forwarded-For "";
    proxy_set_header X-Forwarded-Host "";
    proxy_set_header X-Forwarded-Proto "";
    proxy_set_header X-Real-IP "";
    proxy_set_header Forwarded "";
    proxy_set_header Via "";
    proxy_buffering off;
    proxy_read_timeout 1h;
}
```

## Despliegue en red local (LAN)

Puedes exponer el panel a otros dispositivos de tu red local de dos formas: directamente desde el binario o tras un proxy inverso en la propia LAN.

### Opción A: LAN directa (HTTP)

Al ejecutar el binario directamente, el servidor sirve únicamente **HTTP plano** mediante `ListenAndServe()` (para usar HTTPS es necesario terminar TLS delante con un proxy inverso, como se muestra en la Opción B).

Para escuchar en todas las interfaces o en una IP privada concreta de tu red local:

```sh
# Escucha en 0.0.0.0:8080 con orígenes LAN habilitados y aprobación en terminal
./bin/ai-usage-monitor --lan

# O vincula una IP privada concreta y puerto personalizado
./bin/ai-usage-monitor --bind 192.168.1.50 --port 8080
```

O mediante `/etc/ai-usage-monitor/backend.json`:

```json
{
  "bindAddr": "192.168.1.50",
  "backendPort": 8080,
  "allowLan": true,
  "authMode": "approval",
  "db": "/var/lib/ai-usage-monitor/usage.db"
}
```

Comportamiento de orígenes y cookies en LAN directa:

- Si `bindAddr` no es loopback ni dirección no especificada (`0.0.0.0` / `::`) y no defines `origin`, el servidor toma `http://<bindAddr>:<port>` como origen principal por defecto (con `0.0.0.0` mantiene `http://127.0.0.1:<port>`).
- Cualquier `bindAddr` no-loopback o `authMode: "local"` activa automáticamente `allowLan: true`. Con `allowLan: true`, `Origin` permite peticiones HTTP/HTTPS procedentes de subredes privadas/locales (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `169.254.0.0/16`, `fc00::/7`, `fe80::/10`, loopback) y nombres mDNS `*.local`. Los orígenes externos (p. ej. `https://evil.com`) y las peticiones `Sec-Fetch-Site: cross-site` siguen rechazándose con `403`.
- **Cookies en LAN HTTP vs HTTPS**: los navegadores rechazan cookies con prefijo `__Host-` o atributo `Secure` sobre `http://` no-loopback. Por ello, cuando `allowLan` está activo y la petición llega por HTTP plano no-loopback (p. ej. `http://192.168.1.50:8080` o `http://monitor.local:8080`), el servidor emite la cookie `usage-monitor` (`Secure: false`, `HttpOnly`, `SameSite=Strict`). En HTTPS (tras un proxy inverso como en la Opción B) o en loopback HTTP (`127.0.0.1`, `localhost`, `::1`) mantiene `__Host-usage-monitor` (`Secure: true`).
- **Nota de transporte**: HTTP plano en LAN no cifra tokens ni cookies en tránsito. Usa HTTPS (opción B) si compartes la red Wi-Fi/LAN con dispositivos no confiables.
- Si utilizas [ops/systemd/ai-usage-monitor.service](../ops/systemd/ai-usage-monitor.service), `RestrictAddressFamilies=AF_INET AF_INET6` ya permite sockets IPv4/IPv6 en LAN; restringe igualmente el puerto `8080` en el firewall (`ufw`/`nftables`) a tu subred local.

### Opción B: LAN tras proxy inverso (HTTPS o dominio `.local`)

Para publicar el panel en LAN con TLS (p. ej. `https://usage.home.local` o `https://192.168.1.50` con Nginx o Caddy):

1. Mantén el backend escuchando en loopback (`"bindAddr": "127.0.0.1"`, `"authMode": "approval"`).
2. Configura `"origin": "https://usage.home.local"` (y `"allowedOrigins"` si procede; si terminas sirviendo HTTP plano LAN tras proxy local, activa `"allowLan": true`).
3. Haz que el proxy **limpie todas las cabeceras de reenvío** (`X-Forwarded-*`, `X-Real-IP`, `Forwarded`, `Via`) como en el bloque Nginx anterior; de lo contrario el backend devolverá `403 Forbidden`.
4. Si el proxy envía `Host: usage.home.local` o `Host: 127.0.0.1:8080` por HTTP loopback pero el navegador accede por HTTPS externo, asegúrate de configurar `"origin": "https://usage.home.local"` y que el `Host` reenviado coincida con `origin` (o termina TLS antes manteniendo `proxy_set_header Host usage.home.local`) para que el servidor detecte el esquema HTTPS al emitir la cookie `__Host-usage-monitor`.

> [!WARNING]
> **No combines un proxy inverso con `authMode: "local"`**: el backend comprueba la dirección TCP `RemoteAddr` de la conexión entrante. Detrás de un proxy inverso, `RemoteAddr` será la IP loopback o LAN del proxy, lo que permitiría que clientes externos alcanzaran el panel sin aprobación. Usa siempre `authMode: "approval"` detrás de cualquier proxy.

## Aprobación de accesos de navegador

Por defecto (`authMode: "approval"`) no hay credencial que pegar: al abrir `/access`, el navegador crea un pedido, muestra un código corto (`XXXX-XXXX`) y espera. El pedido caduca a los 10 minutos y solo se puede aprobar desde la máquina que ejecuta el servidor.

### Aprobación en la terminal del servidor

- **Con TTY** (`./bin/ai-usage-monitor` en una terminal interactiva): por cada pedido nuevo aparece `[acceso] Navegador <IP> solicita acceso (código <código>). ¿Permitir? [s/n]`.
- **Sin TTY** (systemd, contenedor o SSH sin terminal interactiva): el log indica que hay que aprobar manualmente y puedes usar los subcomandos desde la misma máquina, con la misma configuración y base de datos:

```sh
# Lista pedidos pendientes (código, IP y caducidad)
sudo -u usage-monitor USAGE_MONITOR_CONFIG=/etc/ai-usage-monitor/backend.json \
  /usr/local/bin/ai-usage-monitor requests

# Aprueba o deniega un pedido concreto
sudo -u usage-monitor USAGE_MONITOR_CONFIG=/etc/ai-usage-monitor/backend.json \
  /usr/local/bin/ai-usage-monitor approve ABCD2345
sudo -u usage-monitor USAGE_MONITOR_CONFIG=/etc/ai-usage-monitor/backend.json \
  /usr/local/bin/ai-usage-monitor deny ABCD2345

# Revoca todas las sesiones y pedidos pendientes
sudo -u usage-monitor USAGE_MONITOR_CONFIG=/etc/ai-usage-monitor/backend.json \
  /usr/local/bin/ai-usage-monitor revoke
```

Estos comandos abren directamente `usage.db` y `machine.key`, así que deben ejecutarse como el usuario propietario de `/var/lib/ai-usage-monitor` (`usage-monitor`) o con permisos de lectura/escritura sobre esos archivos. `approve`/`deny` aceptan el código con o sin guion y en minúsculas.

### Vida útil y cookies

- El pedido pendiente caduca a los 10 minutos; como máximo se acumulan 20 pedidos pendientes y cada IP puede crear 20 pedidos por minuto.
- Tras la aprobación, el navegador que pidió acceso canjea la sesión una sola vez. La sesión **no caduca**: permanece válida hasta `revoke` o hasta cerrar sesión, y la cookie de sesión dura hasta un año.
- La cookie de pedido `usage-monitor-request` (`Path=/auth`, `HttpOnly`, `SameSite=Strict`) ata la aprobación al navegador que la solicitó; la cookie de sesión es `__Host-usage-monitor` en HTTPS/loopback y `usage-monitor` en HTTP plano de LAN.
- `AUTH_MODE=local` (o `--local`/`--no-token`) es un bypass explícito: los clientes de red local entran sin aprobación. Úsalo solo en redes de confianza.

### Actualización desde versiones con token

Al actualizar desde una versión con tokens de acceso, los tokens emitidos por CLI o configurados de forma estática ya no se pueden canjear: la ruta de canje ya no existe y la tabla `accesses` se elimina al abrir la base de datos. Las sesiones antiguas solo siguen siendo válidas si su fila de `sessions` no había caducado; para empezar limpio ejecuta `revoke` y vuelve a aprobar cada navegador.

## Modo local sin aprobación en red local (`AUTH_MODE=local`)

Para entornos privados donde no quieras aprobar cada navegador desde la red local:

```sh
# Activa el modo local sin aprobación conservando el bindAddr / BIND_ADDR configurado
# (por defecto 127.0.0.1; si backend.json o BIND_ADDR fijan p. ej. 0.0.0.0, lo mantiene)
./bin/ai-usage-monitor --local

# Fuerza escucha únicamente en loopback aunque bindAddr / BIND_ADDR apunten a otra IP
./bin/ai-usage-monitor --local --bind 127.0.0.1

# Accesible desde toda la red local (0.0.0.0) sin pantalla /access
./bin/ai-usage-monitor --lan --local
```

Ten en cuenta que `--local` (y `--no-token`) conserva cualquier `bindAddr` / `BIND_ADDR` configurado (`127.0.0.1` por defecto, o p. ej. `0.0.0.0` si se definió en `backend.json` o en el entorno), salvo que pases explícitamente `--bind 127.0.0.1`.

O mediante configuración/variables de entorno (`AUTH_MODE=local`, `BIND_ADDR=0.0.0.0`; también se normalizan `"lan"`, `"no-token"` y `"local-no-token"` a `"local"`):

```json
{
  "bindAddr": "0.0.0.0",
  "backendPort": 8080,
  "authMode": "local",
  "allowLan": true,
  "db": "/var/lib/ai-usage-monitor/usage.db"
}
```

Qué hace exactamente el modo `local`:

- `GET /auth/session` responde `200` con `{"authMode":"local","csrf":""}` sin requerir cookie ni aprobación.
- El frontend carga directamente `/` sin redirigir a `/access` y oculta el botón **Cerrar sesión**.
- Todo el tráfico pasa por la comprobación `IsLocalNetworkAddr(r.RemoteAddr)` (en el perímetro HTTP, autenticación, SSE y manejador 404): solo acepta loopback (`127.0.0.0/8`, `::1`), direcciones privadas RFC1918 (`10/8`, `172.16/12`, `192.168/16`), link-local unicast (`169.254/16`, `fe80::/10`) y IPv6 ULA (`fc00::/7`). Cualquier IP pública o externa es rechazada con `403 Forbidden`.
- Las rutas de ingesta local (`POST /api/ingest`, `POST /api/agents/register`, `POST /api/hooks/{agent}`) siguen exigiendo `Authorization: Bearer <INGEST_KEY>` y, en modo `local`, también quedan restringidas a `RemoteAddr` de red local.

> [!CAUTION]
> **Advertencias de seguridad del modo local sin aprobación (`AUTH_MODE=local`)**:
> - Cualquier usuario o dispositivo conectado a la misma red local (o cuenta local en la máquina) podrá consultar todas las métricas, sesiones y costes sin credenciales.
> - **Nunca** expongas una instancia en modo `local` mediante redirección de puertos del router, túneles públicos (Cloudflare Tunnel, ngrok, Tailscale Funnel) ni proxies inversos externos: el servidor vería la IP local del túnel/proxy y concedería acceso sin aprobación a Internet.
> - Aunque no haya aprobación de sesión, la política de `Origin`, el bloqueo de `Sec-Fetch-Site: cross-site`, el rechazo de cabeceras de proxy y la CSP estricta siguen activos para impedir que sitios web externos en tu navegador lean el panel local.

## Operación y copias de seguridad

Aprobar pedidos o revocar accesos desde una sesión administrativa:

```sh
sudo -u usage-monitor USAGE_MONITOR_CONFIG=/etc/ai-usage-monitor/backend.json /usr/local/bin/ai-usage-monitor requests
sudo -u usage-monitor USAGE_MONITOR_CONFIG=/etc/ai-usage-monitor/backend.json /usr/local/bin/ai-usage-monitor approve ABCD2345
sudo -u usage-monitor USAGE_MONITOR_CONFIG=/etc/ai-usage-monitor/backend.json /usr/local/bin/ai-usage-monitor deny ABCD2345
sudo -u usage-monitor USAGE_MONITOR_CONFIG=/etc/ai-usage-monitor/backend.json /usr/local/bin/ai-usage-monitor revoke
```

- `requests` lista los pedidos pendientes con código, IP y caducidad; `approve`/`deny` deciden uno concreto.
- `revoke` elimina todas las sesiones y pedidos pendientes de SQLite, cierra sesiones activas y revoca de inmediato los flujos SSE (`event: expired`).
- Borrar `/var/lib/ai-usage-monitor/machine.key` y reiniciar el servicio invalida de inmediato todas las sesiones selladas.
- Usa `sqlite3 /var/lib/ai-usage-monitor/usage.db ".backup '/ruta/backup.db'"` para copias consistentes con WAL activo.
- Comprueba el estado del servicio con `sudo systemctl status ai-usage-monitor`.
