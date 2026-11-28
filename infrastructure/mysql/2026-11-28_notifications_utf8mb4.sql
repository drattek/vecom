-- Convierte las tablas de notificaciones a utf8mb4. Ver ADR 0012.
--
-- 2026-11-25_telegram_notifications.sql no indicaba el juego de caracteres, así
-- que las tablas heredaron el de la base. Con utf8mb3 no caben los caracteres de
-- 4 bytes (los emojis de los avisos, el nombre de Telegram de una persona o un
-- texto del marketplace) y MySQL responde "Error 3988: Conversion from
-- collation utf8mb4_general_ci into utf8mb3_general_ci impossible".
--
-- Ejecutar a mano contra la base de core-orchestrator. No requiere desplegar ni
-- reiniciar. Es re-ejecutable y conserva los datos. Solo toca las tablas de
-- notificaciones; ninguna se une con otras por columnas de texto.
--
-- Tras ejecutarlo, los avisos que fallaban al guardarse y se reintentan (p. ej.
-- errores de publicación de las últimas 72 horas) pueden salir enseguida.

ALTER TABLE ecom_notification_settings     CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci;
ALTER TABLE ecom_user_telegram_links       CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci;
ALTER TABLE ecom_notification_preferences  CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci;
ALTER TABLE ecom_notification_deliveries   CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci;
ALTER TABLE ecom_notification_incidents    CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci;
ALTER TABLE ecom_erp_sync_state            CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci;
ALTER TABLE ecom_channel_listing_closures  CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci;
ALTER TABLE ecom_scheduled_job_runs        CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci;

-- Verificación: las ocho deben mostrar utf8mb4_general_ci.
SELECT TABLE_NAME, TABLE_COLLATION
FROM information_schema.TABLES
WHERE TABLE_SCHEMA = DATABASE()
  AND TABLE_NAME IN (
      'ecom_notification_settings', 'ecom_user_telegram_links', 'ecom_notification_preferences',
      'ecom_notification_deliveries', 'ecom_notification_incidents', 'ecom_erp_sync_state',
      'ecom_channel_listing_closures', 'ecom_scheduled_job_runs')
ORDER BY TABLE_NAME;
