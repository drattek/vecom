-- Tienda oficial de cada publicación de MercadoLibre, para filtrar la vista
-- "MercadoLibre · Publicaciones". Es una copia de lo último leído en
-- MercadoLibre (la fuente de verdad), no un dato de negocio propio.
--
-- official_store_external_id guarda la publicación a la que corresponde la
-- lectura: si la fila se republica con otro external_id, vuelve a contar como
-- "sin leer". official_store_id NULL con una lectura vigente = sin tienda.
--
-- Ejecutar a mano contra la base de core-orchestrator.

ALTER TABLE ecom_channel_product_map
    ADD COLUMN official_store_id BIGINT UNSIGNED DEFAULT NULL,
    ADD COLUMN official_store_external_id VARCHAR(100) DEFAULT NULL,
    ADD COLUMN official_store_checked_at TIMESTAMP NULL DEFAULT NULL;
