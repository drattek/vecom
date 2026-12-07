# ADR 0014 — Stock apartado por ventas sin entregar

- Estado: ACEPTADO (2026-12-07). Fase 1 implementada; fases 3 y 4 pendientes.
- Alcance: `core-orchestrator`, `admin-dashboard` y una marca de tiempo en
  `synapse-bridge`.
- DDL: `infrastructure/mysql/2026-12-07_stock_holds.sql` (se ejecuta a mano).
- Cambia el "solo lectura" del ADR 0010 respecto al stock.

## Contexto

El ERP y Nissan descuentan existencia hasta que la venta se entrega al cliente.
Mientras tanto, los canales siguen recibiendo piezas que ya están vendidas.

## Decisión

### Lo apartado se calcula, no se guarda

`ecom_product_stock.available_qty` no se modifica (la sincronización del ERP lo
sobrescribe). Lo apartado se calcula a partir de `ecom_sales` y
`ecom_sale_items`:

    disponible = max(0, existencia - apartado)

Solo cuentan las líneas vinculadas a un producto.

### Qué aparta stock

Se evalúa en este orden; manda la primera que aplique.

| # | Situación | ¿Aparta? |
|---|---|---|
| 1 | MercadoLibre Full (`logistic_type = fulfillment`) | No |
| 2 | Pedido de Odoo en borrador | No |
| 3 | Entregado (en Odoo, "enviado" cuenta como entregado) | Hasta la siguiente sincronización de stock |
| 4 | No entregado, aunque después se cancele o reembolse | 10 días desde que se detecta |
| 5 | Venta o envío cancelado | No |
| 6 | Pago rechazado o reembolsado antes de enviarse | No |
| 7 | "No aplica envío": en MercadoLibre (acordar con el comprador) | Sí |
| 7 | "No aplica envío": en Odoo (pedido sin entrega física) | No |
| 8 | Todo lo demás, incluido pago pendiente y estado desconocido | Sí |

No hay liberación manual ni caducidad: fuera de los casos anteriores, la venta
sigue apartada hasta que cambie su estado en la plataforma.

### Liberación tras la entrega

Una venta entregada se libera cuando se aplica una sincronización de stock que
**empezó a leer después** de que se detectó la entrega: `stock` para productos
de DYNAMICS y `nissan_stock` para los de NISSAN. Un producto sin fuente se
libera al entregarse.

- `synapse-bridge` agrega `startedAt` (milisegundos) a `SyncCompletedEvent`.
- Si el evento no la trae (bridge anterior), se usa la hora en que el core
  empezó a procesarlo menos 2 horas.
- La marca se guarda en `ecom_erp_sync_state.last_applied_started_at`.
- `ecom_sales.delivered_detected_at` y `not_delivered_detected_at` guardan
  cuándo se vio cada estado por primera vez.

### Qué se enviará a cada canal (fase 3)

- MercadoLibre, cada cuenta: existencia menos **todo** lo apartado, incluidas
  sus propias ventas. La plataforma ya descontó la venta, pero el siguiente
  envío es un número absoluto que la volvería a subir; además, una venta en una
  publicación no descuenta las demás publicaciones del producto.
- Odoo: existencia menos lo apartado por otras conexiones. Se escribe
  `qty_available` (existencia física) y Odoo aparta aparte sus pedidos sin
  entregar. Sus ventas ya entregadas sí se restan hasta que el ERP las
  registre.

### Ventas de más de 90 días (fase 3)

El job de ventas deja de consultarlas a los 90 días. Un worker diario busca las
que sigan apartando stock; solo si hay alguna, la consulta en su plataforma,
guarda el estado y avisa por Telegram de las que sigan apartadas.

## Fases

1. Cálculo y visibilidad: apartado por producto, vista "Stock apartado" con las
   líneas sin vincular. No cambia lo que se envía a los canales.
2. Revisión del negocio de lo apartado contra la realidad.
3. Envío a canales con una sola función de disponible, cola con reintentos,
   worker de más de 90 días y activación desde el sistema (sin variables nuevas).
4. Bajar el intervalo de lectura de ventas a 15 minutos.

## Consecuencias y límites

- Entre una venta y su lectura puede haber sobreventa.
- Un pedido de Odoo con entrega parcial aparta la cantidad completa hasta que se
  entrega todo.
- Si el ERP se captura después de la siguiente sincronización de stock, la pieza
  se muestra disponible hasta la que sí la traiga.
- A los 10 días, un "no entregado" se libera aunque el paquete no haya regresado.
- Las órdenes de MercadoLibre sin envío no llegan a "entregado" con los datos
  que hoy se leen; hay que revisarlo con un caso real.
