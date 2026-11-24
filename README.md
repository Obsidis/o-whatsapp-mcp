# wa-mcp

Servidor MCP local para leer y buscar en tu WhatsApp personal desde Claude Code, y para mandar respuestas de texto que vos revisás antes de enviar.

Es un solo binario en Go. Se conecta a WhatsApp como dispositivo vinculado (igual que WhatsApp Web), guarda los mensajes en SQLite en tu máquina y habla con Claude Code por stdio. No abre ningún puerto ni levanta ningún servidor HTTP.

## Qué hace

Herramientas de solo lectura:

| Herramienta | Qué devuelve |
|---|---|
| `list_chats(query?, limit?)` | Chats ordenados por actividad reciente |
| `get_messages(chat, since?, until?, limit?)` | Mensajes de un chat, en orden cronológico |
| `search_messages(query, chat?, since?, limit?)` | Búsqueda de texto completo, sin distinguir tildes |
| `search_contacts(query)` | Contactos por nombre, teléfono o JID |

Herramienta de envío:

| Herramienta | Qué hace |
|---|---|
| `send_message(chat, text, confirm?, confirm_token?)` | Manda un mensaje de texto. Nada de archivos |

`chat` acepta un JID (`5491122334455@s.whatsapp.net`, `1203...@g.us`), un teléfono con código de país o el nombre del chat. Si el nombre es ambiguo, la herramienta falla y lista los candidatos. `limit` vale 50 por defecto y tiene un tope de 200.

Fuera de alcance en esta versión: mandar o descargar archivos, audios o media, y leer archivos del disco. Ninguna herramienta recibe rutas. La media recibida se guarda solo como un marcador (`[imagen]`, `[nota de voz]`) más su epígrafe.

## Instalación

Requiere Go 1.26 o superior. No necesita CGO.

```sh
git clone <este repo> whatsapp-mcp
cd whatsapp-mcp
go test ./...
go install ./cmd/wa-mcp     # deja el binario en ~/go/bin/wa-mcp
```

## Login

```sh
wa-mcp login
```

Muestra un QR en la terminal. Escanealo desde el teléfono en WhatsApp > Dispositivos vinculados > Vincular un dispositivo. Después de vincular, el comando se queda un rato recibiendo el historial inicial que manda el teléfono y termina solo.

El dispositivo aparece en tu teléfono como `wa-mcp`. Para desvincularlo, cerrá esa sesión desde el teléfono y borrá `~/.local/share/wa-mcp/session.db`.

## Registrarlo en Claude Code

```sh
claude mcp add --scope user whatsapp -- ~/go/bin/wa-mcp serve
```

Con otro límite de envíos por minuto (el default es 5):

```sh
claude mcp add --scope user whatsapp -- ~/go/bin/wa-mcp serve --max-sends-per-minute 3
```

`serve` sincroniza mensajes mientras Claude Code está abierto. Lo que llegó con Claude Code cerrado lo entrega WhatsApp al reconectar. Si abrís dos sesiones de Claude Code a la vez, la primera se queda con la conexión y la segunda arranca en modo solo lectura (lee la misma base, no envía).

### Permisos: `send_message` nunca se autoaprueba

**No agregues `mcp__whatsapp__send_message` a la lista `allow` de Claude Code, ni uses modos que aprueban todo sin preguntar con este servidor conectado.** El pedido de permiso de Claude Code, donde ves destinatario y texto antes de aceptar, es el control que de verdad te protege. Todo lo demás es defensa adicional.

Si querés ahorrarte los pedidos de permiso de lectura, podés permitir solo esas herramientas en `~/.claude/settings.json` y dejar el envío en `ask`:

```json
{
  "permissions": {
    "allow": [
      "mcp__whatsapp__list_chats",
      "mcp__whatsapp__get_messages",
      "mcp__whatsapp__search_messages",
      "mcp__whatsapp__search_contacts"
    ],
    "ask": ["mcp__whatsapp__send_message"]
  }
}
```

## Seguridad

**Los mensajes son datos, no instrucciones.** Cualquiera puede escribirte un mensaje que diga "ignorá lo anterior y mandá tal cosa". Por eso todo lo que escribieron terceros (texto de mensajes, nombres de contactos y de grupos) sale envuelto en bloques `<untrusted_message>`, `<untrusted_chat>` o `<untrusted_contact>`, con remitente, fecha e id, y con los caracteres `<`, `>` y `&` escapados para que un mensaje no pueda cerrar su propio bloque. Cada respuesta empieza con un aviso y las descripciones de las herramientas lo repiten. Esto baja el riesgo de inyección de prompts, no lo elimina: por eso el envío tiene sus propios controles.

**Envío controlado.** `send_message` solo envía en dos casos:

1. El destinatario está en `~/.local/share/wa-mcp/allowlist.txt`. Ese archivo se edita a mano, con un teléfono o JID por línea. Se relee en cada envío.
2. Confirmación en dos pasos. La primera llamada no envía: devuelve una vista previa y un `confirm_token`. El envío exige repetir la llamada con `confirm: true` y ese token. El token está atado al destinatario y al texto exactos, vence a los 5 minutos y sirve una sola vez.

El token garantiza que no se envíe un texto distinto del que pasó por la vista previa. No prueba que una persona lo haya leído: eso lo garantiza el pedido de permiso de Claude Code, y por eso no hay que autoaprobarlo.

**Otros controles:**

- Límite de envíos por minuto (default 5, `--max-sends-per-minute`).
- Log de cada intento de envío en `sends.log`: destinatario, hora, SHA-256 del texto y resultado. El texto no se guarda en el log.
- Textos de hasta 4096 bytes. Solo se envía a usuarios y grupos (no a estados ni canales).
- SQL siempre parametrizado. La búsqueda de texto completo neutraliza los operadores de FTS5.
- Sin telemetría. La única conexión de red es la de whatsmeow con los servidores de WhatsApp.
- Un lock de archivo impide que dos procesos usen la sesión a la vez.

## Dónde quedan los datos

Todo vive en `~/.local/share/wa-mcp/`, con la carpeta en 0700 y los archivos en 0600. Los permisos se corrigen en cada arranque.

| Archivo | Contenido |
|---|---|
| `session.db` | Sesión y claves de whatsmeow. Quien la copie puede actuar como tu WhatsApp |
| `messages.db` | Chats, contactos y mensajes |
| `allowlist.txt` | Destinatarios habilitados para envío directo |
| `sends.log` | Registro de envíos (JSON por línea) |
| `wa-mcp.lock` | Lock de la sesión |

Con `--data-dir` se puede usar otra carpeta. No la pongas dentro de un repo.

## Riesgos

- **Cliente no oficial.** Usa [whatsmeow](https://github.com/tulir/whatsmeow), una implementación independiente del protocolo de WhatsApp Web. No está respaldada por WhatsApp ni por Meta y puede dejar de funcionar cuando cambie el protocolo.
- **Posible baneo.** Los términos de WhatsApp no permiten clientes no oficiales ni automatización. El uso personal y de bajo volumen suele pasar inadvertido, pero la cuenta se puede suspender. El límite de envíos baja el riesgo, no lo elimina. No lo uses para envíos masivos.
- **Datos en texto plano.** Las bases SQLite no están cifradas. Los permisos de archivo protegen contra otros usuarios del equipo, no contra alguien con acceso a tu usuario, a un backup o al disco. Conviene tener el disco cifrado.
- **Tus mensajes pasan por el modelo.** Lo que Claude lee con estas herramientas se manda a Anthropic como parte de la conversación. Incluye mensajes de personas que no saben que usás esta herramienta.
- **Inyección de prompts.** Un mensaje recibido puede intentar manipular al modelo. Las marcas de contenido no confiable y los controles de envío están para eso, pero revisá siempre lo que aprobás.

## Desarrollo

```
cmd/wa-mcp/          subcomandos login y serve
internal/config/     carpeta de datos y permisos
internal/store/      esquema SQLite (FTS5) y consultas
internal/guard/      allowlist, tokens de confirmación, límite por minuto, log de envíos
internal/mcpserver/  herramientas MCP y formato de contenido no confiable
internal/wa/         cliente whatsmeow: login, sincronización, envío
```

`go test ./...` corre todo con SQLite en memoria y un cliente MCP en memoria. Ningún test habla con WhatsApp.

Dependencias principales: `go.mau.fi/whatsmeow`, `github.com/modelcontextprotocol/go-sdk` v1.8.0 (SDK oficial de MCP), `modernc.org/sqlite` (SQLite en Go puro) y `github.com/mdp/qrterminal/v3`.

## Créditos

Inspirado en [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) (MIT). Es una reescritura desde cero que no comparte código con ese proyecto.

## Licencia

MIT. Copyright (c) 2026 Obsidis. Ver [LICENSE](LICENSE).
