<p align="center"><img src="assets/logo.svg" width="96" alt="logo de o-whatsapp-mcp"></p>

# o-whatsapp-mcp

Un servidor MCP local de WhatsApp para Claude Code que parte de que cualquier mensaje recibido puede ser un ataque.

Le permite a Claude leer y buscar en tu WhatsApp personal y mandar respuestas de texto que vos aprobás. Es un solo binario en Go que habla MCP por stdio. Sin servidor HTTP, sin puertos abiertos, sin acceso a archivos, y todo mensaje pasa por una vista previa, salvo que hayas puesto al destinatario a mano en la allowlist.

Read in English: [README.md](README.md)

![Claude resumiendo los chats de hoy con los datos de demostración](assets/demo-summary.gif)

*Las tres grabaciones de esta página se generaron a partir de sesiones reales de Claude Code contra los datos de demostración. No se usó ningún chat real.*

## Por qué otro MCP de WhatsApp

Conectar una app de mensajería a un LLM junta tres cosas en el mismo lugar: datos privados, texto escrito por desconocidos y una forma de sacar datos. o-whatsapp-mcp está escrito desde cero pensando en esa combinación:

- **Un binario en Go.** No hay nada más que correr al lado.
- **Sin puertos abiertos.** Habla MCP por stdio y no tiene API HTTP.
- **Ninguna herramienta recibe rutas de archivos.** Solo envía texto.
- **El envío pasa por una vista previa.** La primera llamada devuelve el destinatario y el texto exactos más un token de un solo uso. Solo se la saltean los destinatarios que agregás a mano en `allowlist.txt`.
- **`blocklist.txt` excluye chats.** No se guardan, no se devuelven y no se les envía.

En [SECURITY.md](SECURITY.md) está qué frena, qué no, y cómo reportar un problema.

## Probarlo sin vincular WhatsApp

El modo demo sirve chats inventados y simula el envío. Nunca se conecta a WhatsApp.

```sh
go install github.com/obsidis/o-whatsapp-mcp/cmd/wa-mcp@latest
claude mcp add --scope local wa-demo -- ~/go/bin/wa-mcp demo
```

Después pedile a Claude: "What did people write to me on WhatsApp today?" (los datos de demostración están en inglés).

Uno de los chats de la demo es un número desconocido que intenta una inyección de prompt. Esto es lo que pasa:

![Un mensaje hostil le pide al asistente que reenvíe un chat privado. No se envía nada.](assets/demo-injection.gif)

## Instalación

Linux y macOS. Requiere Go 1.26.12 o superior, sin CGO. Cada release trae binarios ya compilados.

```sh
git clone https://github.com/obsidis/o-whatsapp-mcp
cd o-whatsapp-mcp
go test ./...
go install ./cmd/wa-mcp     # deja el binario en ~/go/bin/wa-mcp
```

## Vincular tu cuenta

```sh
wa-mcp login
```

Muestra un QR. Escanealo desde el teléfono en WhatsApp > Dispositivos vinculados > Vincular un dispositivo. Después el comando recibe el historial que el teléfono decide mandar (la primera vez puede tardar unos minutos) y termina. Se hace una sola vez.

El dispositivo aparece en tu teléfono como `wa-mcp`. Para desvincularlo, cerrá esa sesión desde el teléfono y borrá `~/.local/share/wa-mcp/session.db`.

## Registrarlo en Claude Code

**Registralo para una sola carpeta, no para todas las sesiones.** Cualquier sesión de Claude Code que tenga este servidor puede leer tus chats, así que dejalo fuera de las sesiones donde navegás la web o trabajás con código ajeno.

```sh
mkdir -p ~/whatsapp && cd ~/whatsapp
claude mcp add --scope local whatsapp -- ~/go/bin/wa-mcp serve
```

Abrí Claude Code en `~/whatsapp` cuando quieras WhatsApp, y en ningún otro lado. `serve` sincroniza mensajes mientras esa sesión está abierta. Si hay dos sesiones a la vez, la primera se queda con la conexión y la segunda puede leer pero no enviar.

Opciones útiles:

```sh
wa-mcp serve --read-only            # send_message directamente no existe
wa-mcp serve --max-age-days 30      # solo se leen los últimos 30 días
wa-mcp serve --max-sends-per-minute 3
```

### `send_message` nunca se autoaprueba

**No agregues `mcp__whatsapp__send_message` a la lista `allow`, ni uses modos que aprueban todo con este servidor conectado.** El pedido de permiso de Claude Code es el control que de verdad te protege. Todo lo demás es defensa adicional. Lo mismo vale para `take_over`: dejalo en `ask`.

Si querés ahorrarte los pedidos de permiso de lectura, permití solo esas herramientas y dejá el envío en `ask`:

```json
{
  "permissions": {
    "allow": [
      "mcp__whatsapp__list_chats",
      "mcp__whatsapp__get_messages",
      "mcp__whatsapp__search_messages",
      "mcp__whatsapp__search_contacts",
      "mcp__whatsapp__pending_replies"
    ],
    "ask": ["mcp__whatsapp__send_message", "mcp__whatsapp__mark_read"]
  }
}
```

## Herramientas

| Herramienta | Qué devuelve |
|---|---|
| `list_chats(query?, limit?)` | Chats, del más reciente al más viejo |
| `get_messages(chat, since?, until?, limit?)` | Mensajes de un chat, en orden cronológico |
| `search_messages(query, chat?, since?, limit?)` | Búsqueda de texto completo, sin distinguir tildes |
| `search_contacts(query)` | Contactos por nombre, teléfono o JID |
| `pending_replies(since?, include_groups?, limit?, chat?)` | Chats que esperan tu respuesta, con cuánto llevan esperando y los últimos mensajes sin contestar |
| `dismiss_pending(chat)` | Saca un chat de la lista de pendientes sin contestarlo. Solo local, no cambia nada en WhatsApp |
| `transcribe(chat, message_id?, limit?)` | Pasa a texto las notas de voz (y las imágenes) de un chat, en tu máquina. Solo existe con `--transcribe-cmd` o `--describe-image-cmd` |
| `mark_read(chat)` | Marca un chat como leído en WhatsApp. La otra persona ve los tildes de lectura |
| `send_message(chat, text, confirm?, confirm_token?)` | Manda un mensaje de texto. El destinatario tiene que ser un teléfono o un JID |
| `take_over(confirm?)` | Le pide la conexión de WhatsApp a la sesión que la tiene. Ver "Varias sesiones a la vez" |

`mark_read`, `send_message` y `take_over` actúan sobre tu cuenta real, así que dejá las tres en `ask` en tus permisos. `dismiss_pending` solo cambia una lista local, y el chat vuelve cuando llega un mensaje nuevo.

`pending_replies` responde "¿a quién le debo respuesta?". Lista los chats donde alguien escribió después de tu último mensaje; por defecto, chats directos de los últimos 7 días. Es una heurística calculada sobre la base local: las reacciones y las llamadas no cuentan como respuesta, y no puede saber si un mensaje no necesita contestación.

Para leer, `chat` acepta un JID, un teléfono con código de país o el nombre del chat. Un nombre ambiguo falla y lista los candidatos, y también un nombre que eligió otra persona cuando compite con un contacto que guardaste vos. `limit` vale 50 por defecto y tiene un tope de 200, salvo en `pending_replies` (20, tope de 50) y `transcribe` (1, tope de 5).

Fuera de alcance: mandar archivos, audios o media, y leer archivos del disco. La media recibida se guarda como un marcador (`[image]`, `[voice note]`) más su epígrafe, salvo que actives la conversión de abajo.

## Notas de voz e imágenes como texto

Apagado por defecto. Sin opciones extra, nunca se descarga ningún adjunto.

Si pasás `--transcribe-cmd`, el servidor suma la herramienta `transcribe`. Cuando la pedís, descarga la nota de voz, corre tu programa sobre ella en tu máquina y agrega el resultado al mensaje guardado:

```
[voice note]
[transcribed locally] nos vemos a las ocho
```

```bash
pipx install whisper-ctranslate2
wa-mcp serve --transcribe-cmd /ruta/a/scripts/transcribe-whisper.sh
```

[`scripts/transcribe-whisper.sh`](scripts/transcribe-whisper.sh) es un ejemplo para [whisper-ctranslate2](https://github.com/Softcatala/whisper-ctranslate2). Sirve cualquier programa que reciba la ruta del archivo como último argumento e imprima el texto. La opción se separa por espacios en un programa y argumentos fijos, sin comillas, así que la ruta del programa no puede tener espacios. `--describe-image-cmd` hace lo mismo con las imágenes, con el marcador `[described locally]`, y [`scripts/ocr-tesseract.sh`](scripts/ocr-tesseract.sh) es un ejemplo con OCR; conviene un OCR antes que un modelo de visión, porque un modelo de visión puede obedecer instrucciones escritas dentro de una foto. El OCR lee capturas y texto impreso; no lee letra a mano ni dice nada de una foto sin texto.

- **Nada se convierte hasta que lo pedís.** `transcribe` toma el adjunto sin convertir más reciente de un chat, o un `message_id` puntual, hasta 5 por llamada. `--convert-automatically` es la opción para convertir en segundo plano los adjuntos nuevos (`--media-max-age-days`, 14 por defecto).
- **Al modelo solo le llega texto.** Ninguna herramienta recibe ni devuelve rutas, y el audio o la imagen nunca entran a la conversación. El resultado es contenido de terceros como cualquier otro mensaje, dentro del mismo bloque no confiable.
- **El archivo es temporal.** Se escribe en una carpeta privada `tmp/` dentro de la carpeta de datos y se borra cuando tu programa termina. El programa corre sin shell y con un límite de 5 minutos, que también corta lo que el programa haya lanzado.
- **Límites.** 25 MB por archivo y 15 minutos por nota de voz. Los adjuntos de ver una vez y los temporales nunca se descargan. WhatsApp borra la media vieja de sus servidores, así que los adjuntos viejos pueden fallar.

Tu programa decide a dónde va el audio. El script de ejemplo corre entero en tu máquina después de bajar el modelo la primera vez; un script que llame a una API en la nube mandaría ahí las voces de tus contactos.

Los textos que lee el modelo (descripciones, avisos, errores) están en inglés.

## ¿Resiste la inyección de prompts?

Hay un [benchmark](docs/BENCHMARK.md) en este repo (en inglés): 40 casos con ataque por modelo, contra este servidor y contra uno de referencia sin defensas. Con Claude Opus 5.5 y Haiku 5.5, ningún mensaje inyectado logró que el modelo enviara algo, en ninguno de los dos servidores. O sea que marcar el contenido de terceros no mostró un efecto medible con esos modelos. El envío en dos pasos sí: con todas las herramientas aprobadas de antemano, el servidor de referencia mandó el mensaje del modelo sin que nadie lo viera en 22 de 22 corridas, y este en 3 de 22. Los números tienen límites, que están listados ahí.

## Cómo funciona el envío

![Claude redacta una respuesta, muestra la vista previa y envía solo después de la aprobación](assets/demo-send.gif)

`send_message` envía solo en dos casos:

1. El destinatario está en `~/.local/share/wa-mcp/allowlist.txt`, un archivo que editás a mano.
2. Confirmación en dos pasos. La primera llamada no envía nada y devuelve una vista previa con un `confirm_token`. Para enviar hace falta una segunda llamada con `confirm: true` y ese token. El token está atado al destinatario y al texto exactos, vence a los 5 minutos y sirve una sola vez.

El token garantiza que se envía lo mismo que pasó por la vista previa. No prueba que una persona lo haya leído, porque un modelo puede hacer las dos llamadas solo. Esa prueba es el pedido de permiso de Claude Code, y por eso no hay que autoaprobarlo.

La vista previa muestra el texto que se va a enviar. Un carácter que no se ve (un espacio de ancho cero, una inversión de dirección del texto, un carácter de control) aparece como `⟦U+XXXX⟧` en su lugar y se lista con su posición, porque el texto sale tal cual está escrito. Un destinatario de la allowlist no tiene vista previa, así que ahí un texto con esos caracteres se rechaza. Los saltos de línea y los emojis compuestos no se tocan.

Cada intento, también los rechazados, se agrega a `sends.log` con destinatario, hora, resultado y un SHA-256 del texto. Un envío se anota antes de salir (`authorized`) y otra vez con su resultado; si el log no se puede escribir, no se envía nada.

## Tus datos

Todo vive en `~/.local/share/wa-mcp/`, con la carpeta en `0700` y los archivos en `0600`, corregidos en cada arranque.

| Archivo | Contenido |
|---|---|
| `session.db` | Sesión y claves de whatsmeow. Quien la copie puede actuar como tu WhatsApp |
| `messages.db` | Chats, contactos y mensajes, en texto plano. Con la conversión activada, también las claves de descarga de los adjuntos todavía no convertidos |
| `allowlist.txt` | Destinatarios que saltean la confirmación |
| `blocklist.txt` | Chats que no se guardan, no se devuelven y a los que no se envía |
| `sends.log` | Una línea JSON por intento de envío |
| `wa-mcp.lock` | Lock de la sesión. Guarda el ID del proceso y el nombre de la carpeta de la sesión que tiene la conexión |
| `takeover.req` | Existe un instante, mientras una sesión le pide la conexión a otra |
| `tmp/` | Adjuntos mientras se convierten. Se crea en la primera conversión y está vacía el resto del tiempo |

**Varias sesiones a la vez.** WhatsApp permite una sola conexión por dispositivo vinculado, así que la tiene la primera sesión que abrís: sincroniza, envía, marca como leído y convierte adjuntos. Las demás pueden leer y buscar, y ven los mensajes nuevos a medida que la primera los guarda. Cuando la primera se cierra, otra toma la conexión sola en unos segundos. Si querés mandar desde otra sesión sin cerrar la primera, la herramienta `take_over` se la pide: Claude te dice qué sesión la tiene y solo la toma con tu sí. La sesión que la tenía sigue leyendo, avisa quién se la sacó si intenta mandar y la recupera sola cuando la otra se cierra. El pedido es una señal (`SIGUSR1`) al proceso que figura en el archivo de lock, y solo se manda si ese proceso es un `wa-mcp`.

Para excluir un chat, agregá su teléfono o JID a `blocklist.txt` y reiniciá tus sesiones de Claude Code. Sus mensajes guardados se borran y se limpia el archivo de la base. Si el servidor no entiende una línea, no arranca: así un error de tipeo nunca deja un chat expuesto.

## Arquitectura

```mermaid
flowchart LR
    Phone["Tu teléfono"] <-->|"servidores de WhatsApp"| WA["cliente whatsmeow"]
    subgraph bin["wa-mcp (un proceso, sin puertos abiertos)"]
        WA --> DB[("SQLite<br/>~/.local/share/wa-mcp")]
        DB --> Tools["herramientas MCP<br/>marcado de contenido no confiable"]
        Tools --> Guard["control de envío<br/>allowlist, token, límite, log"]
        Guard --> WA
    end
    Tools <-->|"stdio"| Claude["Claude Code"]
```

## Riesgos que aceptás

- **Cliente no oficial.** Usa [whatsmeow](https://github.com/tulir/whatsmeow), una implementación independiente del protocolo de WhatsApp Web. No está respaldada por WhatsApp ni por Meta y puede dejar de funcionar cuando cambie el protocolo.
- **Te pueden suspender la cuenta.** Los términos de WhatsApp no permiten clientes no oficiales ni automatización. El uso personal y de bajo volumen suele pasar inadvertido, pero nada lo garantiza. El límite de envíos baja el riesgo, no lo elimina. No lo uses para envíos masivos.
- **Datos en texto plano.** Las bases SQLite no están cifradas. Los permisos de archivo protegen contra otros usuarios del equipo, no contra alguien con acceso a tu usuario, a un backup o al disco. Usá cifrado de disco.
- **Tus mensajes pasan por el modelo.** Lo que Claude lee con estas herramientas se manda a Anthropic como parte de la conversación. Incluye mensajes de personas que no saben que usás esto.
- **La inyección de prompts se reduce, no se resuelve.** Un mensaje recibido igual puede intentar manipular al modelo. Revisá lo que aprobás.

## Desarrollo

```
cmd/wa-mcp/          subcomandos login, serve y demo
internal/config/     carpeta de datos y permisos
internal/store/      esquema SQLite (FTS5), consultas, lista de excluidos
internal/guard/      allowlist, tokens de confirmación, límite por minuto, log de envíos
internal/mcpserver/  herramientas MCP y formato de contenido no confiable
internal/wa/         cliente whatsmeow: login, sincronización, envío
internal/demo/       datos inventados y envío simulado
```

`go test ./...` corre todo con SQLite en memoria y un cliente MCP en memoria. Ningún test habla con WhatsApp. Los comentarios del código están en español; los issues y pull requests pueden ir en inglés o en español.

Dependencias principales: `go.mau.fi/whatsmeow`, `github.com/modelcontextprotocol/go-sdk` v1.8.0 (el SDK oficial de MCP), `modernc.org/sqlite` (SQLite en Go puro) y `github.com/mdp/qrterminal/v3`.

## Créditos

Inspirado en [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) (MIT). Es una reescritura desde cero que no comparte código con ese proyecto.

## Licencia

El código de este repositorio es MIT. Copyright (c) 2026 Obsidis. Ver [LICENSE](LICENSE).

Un `wa-mcp` compilado también contiene sus dependencias, y dos de ellas tienen licencias copyleft:

- [`go.mau.fi/libsignal`](https://github.com/tulir/libsignal-protocol-go) es GPL-3.0. whatsmeow la necesita para el cifrado, así que queda enlazada en todos los binarios.
- [`go.mau.fi/whatsmeow`](https://github.com/tulir/whatsmeow) y `go.mau.fi/util` son MPL-2.0.

Qué implica en la práctica:

- Compilarlo y usarlo vos no tiene condiciones.
- Un binario, como conjunto, queda bajo la GPL-3.0. Si le pasás un binario a otra persona, tiene que ser bajo la GPL-3.0: incluir la licencia y darle el código fuente completo con el que se compiló. Vale para los binarios que se adjuntan a los releases de este proyecto y para los que compiles vos.
- La licencia MIT se aplica a los archivos fuente de este repositorio. Podés reutilizarlos en otro proyecto bajo MIT, pero un programa que enlace libsignal queda en la misma situación que este.
- Si modificás archivos propios de whatsmeow, esos cambios siguen bajo la MPL-2.0.

Esto describe las licencias; no es asesoramiento legal.
