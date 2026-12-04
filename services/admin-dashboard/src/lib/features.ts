// Funciones implementadas que se mantienen ocultas en la interfaz.

/**
 * "Ventas → Preguntas" (ADR 0013). Oculta porque la aplicación de MercadoLibre
 * no tiene permiso para leer preguntas (403 en /questions/search). Para volver a
 * mostrarla, cambiar a true una vez concedido el permiso y revinculadas las
 * cuentas.
 */
export const QUESTIONS_ENABLED: boolean = false
