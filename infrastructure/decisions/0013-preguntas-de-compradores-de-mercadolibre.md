# ADR 0013 — Preguntas de compradores de MercadoLibre (solo lectura)

- Estado: IMPLEMENTADO (2026-12-01); **pendiente de probar con MySQL y una cuenta real**.
- Alcance: `core-orchestrator` (job, persistencia, API, aviso) y `admin-dashboard` ("Ventas → Preguntas").
- DDL: `infrastructure/mysql/2026-12-01_marketplace_questions.sql` (se ejecuta a mano).

## Contexto

Las preguntas de compradores solo se ven en MercadoLibre. Por ahora es el único
canal del que se pueden consultar.

## Alcance

- Solo lectura: no se responde ni se elimina nada. Responder requiere otra decisión.
- Fuera de alcance: Odoo, Amazon, mensajes posventa y reclamos.

## Decisión

### Flujo

API de MercadoLibre → `core-orchestrator` → MySQL, como las ventas (ADR 0010).
No pasa por `synapse-bridge`, Redis ni RabbitMQ.

### Job

Módulo `internal/application/questions`, bajo `safe.Supervise`. Cada corrida:

1. Trae **todas** las preguntas `UNANSWERED`, sin límite de antigüedad.
2. Trae las hechas desde el cursor menos 1 hora (en la primera carga, 30 días),
   aunque ya estén respondidas. La búsqueda va de la más nueva a la más antigua
   (`sort_fields=date_created`, `sort_types=DESC`) y se detiene al salir de la ventana.
3. Consulta por ID las guardadas como `unanswered` o `under_review` que no
   aparecieron antes, para registrar su respuesta o cierre. Un 404 las marca `deleted`.

- El cursor es la hora de inicio y solo avanza si los pasos 1 y 2 se recorrieron
  y todo se guardó. Un fallo del paso 3 no lo frena.
- Guardar es idempotente: clave única `(connection_id, external_id)`.
- Un texto vacío (pregunta moderada) no borra el guardado.
- El título y el enlace de cada publicación se leen con `/items/bulk` solo si no
  están guardados. Si falla, la pregunta se guarda sin título.
- La pregunta se vincula al catálogo por `ecom_channel_product_map`.

### Configuración

- El `admin` activa la sincronización automática y fija el intervalo (5 min a
  24 h; 15 min por defecto) desde la propia pantalla, con
  `PUT /api/questions/sync-settings`. Se aplica sin reiniciar.
- No hay variables de entorno: sin configuración guardada está apagada.
- "Sincronizar ahora" funciona aunque esté apagada.
- Las tablas de control tienen las mismas columnas que las de ventas y comparten
  repositorio.

### Permisos y API

| Ruta | Permiso |
|---|---|
| `GET /api/questions` (filtros por conexión, estado y búsqueda) | `questions.view` |
| `GET /api/questions/sync-status` | `questions.view` |
| `POST /api/questions/sync` | `questions.sync` |
| `PUT /api/questions/sync-settings` | solo `admin` |

### Datos personales

No se decodifican ni se guardan datos del comprador. El texto de la pregunta lo
escribe el comprador y podría incluir alguno: no se escribe en los logs.

### Aviso por Telegram

Tipo `new_question` (grupo "Ventas", permiso `questions.view`), apagado por
defecto, como todos (ADR 0012). Un mensaje por pregunta sin responder con
conexión, fecha, publicación, SKU, **texto de la pregunta** y enlace, sin
identificar al comprador.

No se avisan: las de la primera carga, las anteriores a la activación del aviso,
las hechas hace más de 72 horas ni las registradas hace más de 2 horas.

## Puesta en marcha

1. Ejecutar `2026-12-01_marketplace_questions.sql`.
2. Desplegar `core-orchestrator` y `admin-dashboard`.
3. Asignar `questions.view` y `questions.sync` en Configuración → Roles.
4. En Ventas → Preguntas usar "Sincronizar ahora" y comparar con MercadoLibre.
5. Activar la sincronización automática.
6. Cada usuario activa su aviso en Mi perfil.

## Por verificar contra la cuenta real

- Que `/questions/search` respete el filtro `status` y el orden descendente. De
  ese orden depende el corte de la ventana.
- El máximo de `offset` que admite la búsqueda.
- Formato de `date_created` y de la respuesta en `api_version=4`.
- Que la aplicación tenga permiso para leer preguntas.

## Consecuencias

- Una pregunta puede tardar hasta un intervalo en verse y avisarse. Las
  notificaciones de MercadoLibre (tópico `questions`) lo harían inmediato, pero
  la URL de callback actual no apunta a este servidor (ADR 0010).
- Las llamadas crecen con el número de preguntas pendientes.
