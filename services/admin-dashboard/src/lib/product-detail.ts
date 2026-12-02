import { apiClient, getServerErrorMessage } from "@/lib/api"
import {
    paginatedChannelConnectionsResponseSchema,
    type ChannelConnection,
} from "@/lib/schemas/channel-connections"
import {
    attributeChecklistSchema,
    brandOptionsResponseSchema,
    categoryPredictionsResponseSchema,
    channelProductCategorySelectionSchema,
    createListingsResultSchema,
    importListingJobSchema,
    linkedCategorySuggestionsResponseSchema,
    productAttributesSectionSchema,
    productGeneralSchema,
    productAttachmentImportResponseSchema,
    productAttachmentImportResultSchema,
    productImageImportResponseSchema,
    productImageImportResultSchema,
    productVideoImportResponseSchema,
    productVideoImportResultSchema,
    closeListingsResultSchema,
    resyncListingsResultSchema,
    type BrandOption,
    type CategoryPrediction,
    type LinkedCategorySuggestion,
    type ProductDimensionsPatch,
    type ProductGeneralPatch,
    type ProductSeoPatch,
} from "@/lib/schemas/product-details"
import { paginatedBranchesResponseSchema } from "@/lib/schemas/branches"
import { paginatedWarehousesResponseSchema } from "@/lib/schemas/warehouses"
import {
    paginatedStorageDisksResponseSchema,
    type StorageDisk,
} from "@/lib/schemas/storage-disk"
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { useState } from "react"
import type { ZodType } from "zod"

// Hook y formateadores compartidos por las secciones del detalle de producto.
// Viven aparte de ProductDetailPrimitives.tsx porque ese archivo solo exporta
// componentes (requisito de react-refresh para que funcione el fast refresh).

/**
 * useProductSection consulta un endpoint /api/products/{id}/details/{section}
 * y valida la respuesta con su schema. Cada sección se pide por separado, así
 * que abrir el detalle solo trae la pestaña que se está viendo.
 */
export function useProductSection<T>(productId: string | undefined, section: string, schema: ZodType<T>) {
    return useQuery({
        queryKey: ["product-details", productId, section],
        enabled: Boolean(productId),
        queryFn: async () => {
            const response = await apiClient.get(`/api/products/${productId}/details/${section}`)
            return schema.parse(response.data)
        },
    })
}

/**
 * useProductSectionPage es como useProductSection pero para las sub-tablas
 * paginadas del detalle (movimientos de stock, historial de precio): agrega
 * offset/pageSize al query string y mantiene la página anterior visible mientras
 * carga la siguiente (keepPreviousData) para que la tabla no parpadee al paginar.
 */
export function useProductSectionPage<T>(
    productId: string | undefined,
    section: string,
    schema: ZodType<T>,
    page: { offset: number; pageSize: number },
) {
    return useQuery({
        queryKey: ["product-details", productId, section, page.offset, page.pageSize],
        enabled: Boolean(productId),
        placeholderData: keepPreviousData,
        queryFn: async () => {
            const response = await apiClient.get(`/api/products/${productId}/details/${section}`, {
                params: { offset: page.offset, pageSize: page.pageSize },
            })
            return schema.parse(response.data)
        },
    })
}

/**
 * useUpdateProductGeneral aplica una edición inline de la sección General
 * (PATCH /api/products/{id}/details/general). El patch es parcial: cada card
 * manda solo las claves que edita. La respuesta trae el DTO General fresco, con
 * el que se refresca la caché — la misma queryKey que consume la cabecera de
 * ProductDetailPage, así que el título también se actualiza.
 */
export function useUpdateProductGeneral(productId: string | undefined) {
    const queryClient = useQueryClient()

    return useMutation({
        mutationFn: async (patch: ProductGeneralPatch) => {
            const response = await apiClient.patch(`/api/products/${productId}/details/general`, patch)
            return productGeneralSchema.parse(response.data)
        },
        onSuccess: (data) => {
            queryClient.setQueryData(["product-details", productId, "general"], data)
        },
    })
}

/**
 * useUpdateProductDimensions hace un upsert de la sección Dimensiones
 * (PATCH /api/products/{id}/details/attributes/dimensions) y refresca la caché
 * de la sección Atributos con la respuesta.
 */
export function useUpdateProductDimensions(productId: string | undefined) {
    const queryClient = useQueryClient()

    return useMutation({
        mutationFn: async (patch: ProductDimensionsPatch) => {
            const response = await apiClient.patch(
                `/api/products/${productId}/details/attributes/dimensions`,
                patch,
            )
            return productAttributesSectionSchema.parse(response.data)
        },
        onSuccess: (data) => {
            queryClient.setQueryData(["product-details", productId, "attributes"], data)
        },
    })
}

/**
 * useUpdateProductSeo hace un upsert de la sección SEO
 * (PATCH /api/products/{id}/details/attributes/seo) y refresca la caché de la
 * sección Atributos con la respuesta.
 */
export function useUpdateProductSeo(productId: string | undefined) {
    const queryClient = useQueryClient()

    return useMutation({
        mutationFn: async (patch: ProductSeoPatch) => {
            const response = await apiClient.patch(
                `/api/products/${productId}/details/attributes/seo`,
                patch,
            )
            return productAttributesSectionSchema.parse(response.data)
        },
        onSuccess: (data) => {
            queryClient.setQueryData(["product-details", productId, "attributes"], data)
        },
    })
}

// --- Checklist de atributos por canal --------------------------------------

/** Conexiones de canal para el selector del checklist de atributos. */
export function useChannelConnections() {
    return useQuery({
        queryKey: ["channel-connections", "all"],
        staleTime: 5 * 60_000,
        queryFn: async (): Promise<ChannelConnection[]> => {
            const response = await apiClient.get("/api/channel-connections", { params: { pageSize: 100 } })
            return paginatedChannelConnectionsResponseSchema.parse(response.data).channelConnections
        },
    })
}

/**
 * useAttributeChecklist trae, para el producto + conexión, qué atributos espera
 * el canal para su categoría (requerido/opcional + valor actual). Solo corre
 * con una conexión elegida.
 */
export function useAttributeChecklist(productId: string | undefined, connectionId: number | null) {
    return useQuery({
        queryKey: ["product-details", productId, "attributes", "checklist", connectionId],
        enabled: Boolean(productId) && connectionId != null,
        refetchOnWindowFocus: false,
        queryFn: async () => {
            const response = await apiClient.get(
                `/api/products/${productId}/details/attributes/checklist`,
                { params: { connectionId } },
            )
            return attributeChecklistSchema.parse(response.data)
        },
    })
}

/**
 * usePublishChannelListing crea la primera publicación de un producto en una
 * conexión sin sincronización todavía (botón "Publicar" de la vista
 * Sincronización). POST /api/channel-listings/publish solo crea — si la
 * conexión ya tiene alguna publicación para este producto la reporta como
 * skipped en vez de tocarla. Al terminar invalida la sección "sync" para que
 * la card de la conexión pase de "sin sincronizar" a mostrar lo publicado.
 *
 * Timeout ampliado: una publicación nueva en un marketplace encadena varias
 * llamadas externas (token, predictor de categoría, provisioning de atributos,
 * alta del ítem, descripción, compatibilidades) y no entra en los 12 s del
 * cliente por defecto — cortarla ahí deja el alta a medias y sin error visible.
 */
const PUBLISH_LISTING_TIMEOUT_MS = 90_000

/**
 * Un resync completo en Odoo reemplaza las fotos del producto y escribe el
 * título en cada idioma, y puede tardar varios minutos. El core lo deja correr
 * hasta 10 min aunque el cliente se desconecte, así que aquí se espera igual.
 */
const RESYNC_LISTING_TIMEOUT_MS = 600_000

/**
 * Publicar un producto con decenas de listings (p. ej. republicar los que
 * MercadoLibre cerró) puede tardar varios minutos. El core lo deja correr hasta
 * 20 min aunque el cliente se desconecte.
 */
const PUBLISH_PRODUCT_TIMEOUT_MS = 1_200_000

export function usePublishChannelListing(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        // officialStoreId solo aplica a MercadoLibre; sin él se publica sin tienda oficial.
        mutationFn: async (input: { connectionId: number; sku: string; officialStoreId?: number }) => {
            const response = await apiClient.post(
                "/api/channel-listings/publish",
                { connectionId: input.connectionId, skus: [input.sku], officialStoreId: input.officialStoreId },
                { timeout: PUBLISH_PRODUCT_TIMEOUT_MS },
            )
            return createListingsResultSchema.parse(response.data)
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "sync"] })
        },
    })
}

/**
 * useImportMeliListing vincula al producto una publicación que ya existe en
 * MercadoLibre (botón "Importar publicación existente"). El POST valida el
 * número de parte y arranca la importación en segundo plano en el core,
 * respondiendo enseguida con un job: la importación (que incluye convertir y
 * subir imágenes) puede tardar más de lo que un proxy espera una respuesta
 * (Cloudflare corta a los 100 s con un 524), así que el avance se consulta con
 * useImportMeliListingJob.
 */
export function useImportMeliListing(productId: string | undefined) {
    return useMutation({
        mutationFn: async (input: { connectionId: number; externalId: string }) => {
            const response = await apiClient.post(
                `/api/products/${productId}/details/sync/${input.connectionId}/import-listing`,
                { externalId: input.externalId },
            )
            return importListingJobSchema.parse(response.data)
        },
    })
}

// Cada cuánto se consulta el avance de una importación en curso.
const IMPORT_JOB_POLL_MS = 2_000

/**
 * useImportMeliListingJob consulta el avance del job cada 2 s mientras siga en
 * "running" (y se detiene al terminar). Con cada cambio se invalida el producto,
 * porque la importación va actualizando su nombre, categoría, imágenes, etc.
 */
export function useImportMeliListingJob(productId: string | undefined, jobId: string | null) {
    const queryClient = useQueryClient()
    return useQuery({
        queryKey: ["import-listing-job", productId, jobId],
        enabled: Boolean(productId) && jobId != null,
        queryFn: async () => {
            const response = await apiClient.get(`/api/products/${productId}/import-listing-jobs/${jobId}`)
            const job = importListingJobSchema.parse(response.data)
            queryClient.invalidateQueries({ queryKey: ["product-details", productId] })
            return job
        },
        refetchInterval: (query) => (query.state.data?.status === "running" || !query.state.data ? IMPORT_JOB_POLL_MS : false),
        // Un fallo puntual de red mientras se consulta no debe detener el avance.
        retry: 3,
    })
}

/** Cuántas categorías sugeridas se piden a MercadoLibre. */
const CATEGORY_PREDICTION_LIMIT = 5

/**
 * useCategoryPrediction sugiere categorías de MercadoLibre a partir de un
 * texto (nombre del producto) — paso previo, en el selector de categoría de
 * Sincronización, a dejar elegir del árbol completo (ver ADR 0005). Solo
 * corre con conexión y título disponibles; no se cachea entre productos
 * distintos (queryKey incluye el título).
 */
export function useCategoryPrediction(connectionId: number | null, title: string | undefined) {
    return useQuery({
        queryKey: ["category-prediction", connectionId, title],
        enabled: connectionId != null && Boolean(title),
        queryFn: async (): Promise<CategoryPrediction[]> => {
            const response = await apiClient.get("/api/marketplaces/mercadolibre/category-predictor", {
                params: { connectionId, title, limit: CATEGORY_PREDICTION_LIMIT },
            })
            return categoryPredictionsResponseSchema.parse(response.data).predictions
        },
    })
}

/**
 * useLinkedCategorySuggestions trae las categorías externas recomendadas de una
 * conexión: las que Settings → Categorías ya vinculó con una categoría local del
 * producto (p. ej. la creada automáticamente al publicar en MercadoLibre).
 */
export function useLinkedCategorySuggestions(productId: string | undefined, connectionId: number | null) {
    return useQuery({
        queryKey: ["product-details", productId, "category-suggestions", connectionId],
        enabled: Boolean(productId) && connectionId != null,
        queryFn: async (): Promise<LinkedCategorySuggestion[]> => {
            const response = await apiClient.get(
                `/api/products/${productId}/details/sync/${connectionId}/category-suggestions`,
            )
            return linkedCategorySuggestionsResponseSchema.parse(response.data).suggestions
        },
    })
}

/**
 * useSelectChannelCategory guarda, para (producto, conexión), la categoría
 * externa elegida en el selector de Sincronización antes de que exista
 * ninguna publicación (ver ADR 0005) — el paso previo a que el checklist de
 * atributos y el botón "Publicar" queden disponibles. Invalida tanto "sync"
 * (para que el selector desaparezca) como el checklist de esa conexión (para
 * que muestre los atributos de la categoría recién elegida).
 */
export function useSelectChannelCategory(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: { connectionId: number; externalCategoryId: string }) => {
            const response = await apiClient.post(
                `/api/products/${productId}/details/sync/${input.connectionId}/category`,
                { externalCategoryId: input.externalCategoryId },
            )
            return channelProductCategorySelectionSchema.parse(response.data)
        },
        onSuccess: (_data, variables) => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "sync"] })
            queryClient.invalidateQueries({
                queryKey: ["product-details", productId, "attributes", "checklist", variables.connectionId],
            })
        },
    })
}

/**
 * useResyncChannelListing empuja, a cada publicación activa del producto en
 * una conexión, todos los campos que ese canal permite modificar después de
 * creada (atributos, descripción, imágenes — categoría/título también en
 * Odoo) — a diferencia del worker automático, que solo sincroniza precio y
 * stock. POST /api/channel-listings/resync solo necesita el id numérico del
 * producto (a diferencia de "Publicar", no depende del SKU).
 *
 * Mismo timeout ampliado que usePublishChannelListing: un resync también
 * descarga y sube imágenes al marketplace.
 */
export function useResyncChannelListing(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: { connectionId: number }) => {
            const response = await apiClient.post(
                "/api/channel-listings/resync",
                { connectionId: input.connectionId, productId: Number(productId) },
                { timeout: RESYNC_LISTING_TIMEOUT_MS },
            )
            return resyncListingsResultSchema.parse(response.data)
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "sync"] })
        },
    })
}

/**
 * useSyncChannelCompatibilities reporta solo las compatibilidades de vehículos
 * del producto a sus publicaciones existentes en una conexión (POST
 * /api/channel-listings/compatibilities), sin tocar precio, stock, atributos
 * ni imágenes, y aunque la publicación esté pausada.
 */
export function useSyncChannelCompatibilities(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: { connectionId: number }) => {
            const response = await apiClient.post(
                "/api/channel-listings/compatibilities",
                { connectionId: input.connectionId, productId: Number(productId) },
                { timeout: PUBLISH_LISTING_TIMEOUT_MS },
            )
            return resyncListingsResultSchema.parse(response.data)
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "sync"] })
        },
    })
}

/**
 * useCloseChannelListings cierra en el marketplace las publicaciones indicadas
 * (solo paused/under_review; las closed no necesitan llamada). Es el primer
 * paso de "Resincronizar" cuando cambió la categoría: una vez cerradas, el
 * siguiente "publicar" crea publicaciones nuevas en vez de saltarlas.
 */
export function useCloseChannelListings(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: { connectionId: number; listingIds: number[] }) => {
            const response = await apiClient.post(
                "/api/channel-listings/close",
                { connectionId: input.connectionId, productId: Number(productId), listingIds: input.listingIds },
                { timeout: PUBLISH_LISTING_TIMEOUT_MS },
            )
            return closeListingsResultSchema.parse(response.data)
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "sync"] })
        },
    })
}

type SetProductAttributeInput = {
    attributeId: number
    valueText?: string
    valueNumber?: number
    valueBoolean?: boolean
    valueDate?: string
    optionId?: number
}

/** Guarda el valor de un atributo del producto (PUT /api/products/{id}/attributes). */
export function useSetProductAttribute(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: SetProductAttributeInput) => {
            await apiClient.put(`/api/products/${productId}/attributes`, input)
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "attributes"] })
        },
    })
}

/** Borra el valor de un atributo del producto (DELETE /api/product-attributes/{id}). */
export function useDeleteProductAttribute(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (productAttributeId: number) => {
            await apiClient.delete(`/api/product-attributes/${productAttributeId}`)
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "attributes"] })
        },
    })
}

type AddChannelAttributeValueInput = {
    sku: string
    connectionId: number
    externalKey: string
    dataType: "text" | "number" | "boolean" | "date"
    value: string | number | boolean
}

/**
 * useAddChannelAttributeValue crea, para un canal cuyo `attributeScope` es
 * `product` (Odoo), un atributo nuevo del producto: resuelve/crea la cadena
 * ecom_attributes / ecom_channel_attributes (slot dynamic_field) /
 * ecom_channel_attribute_map y escribe el valor en una sola llamada
 * (POST /api/channel-attribute-values). Refresca el checklist y la sección
 * Atributos para que la fila nueva aparezca.
 */
export function useAddChannelAttributeValue(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: AddChannelAttributeValueInput) => {
            await apiClient.post("/api/channel-attribute-values", {
                sku: input.sku,
                connectionId: input.connectionId,
                externalKey: input.externalKey,
                dataType: input.dataType,
                value: input.value,
            })
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "attributes"] })
        },
    })
}

// --- Multimedia: imágenes por URL ----------------------------------------

/** Discos de almacenamiento para el selector del diálogo "Agregar imágenes". */
export function useStorageDisks() {
    return useQuery({
        queryKey: ["storage-disks", "all"],
        staleTime: 5 * 60_000,
        queryFn: async (): Promise<StorageDisk[]> => {
            const response = await apiClient.get("/api/storage-disks", { params: { pageSize: 100 } })
            return paginatedStorageDisksResponseSchema.parse(response.data).storageDisks
        },
    })
}

/**
 * Invalida las cachés que dependen de las imágenes del producto: la sección
 * Multimedia y la sección General (la portada del encabezado sale del DTO
 * General).
 */
function invalidateProductImages(queryClient: ReturnType<typeof useQueryClient>, productId: string | undefined) {
    queryClient.invalidateQueries({ queryKey: ["product-details", productId, "media"] })
    queryClient.invalidateQueries({ queryKey: ["product-details", productId, "general"] })
}

type AddProductImagesInput = {
    storageDiskId: number
    images: { url: string; isFirst: boolean }[]
}

/** Alta masiva de imágenes por URL (POST /api/products/{id}/images/bulk). */
export function useAddProductImages(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: AddProductImagesInput) => {
            const response = await apiClient.post(`/api/products/${productId}/images/bulk`, input)
            return productImageImportResponseSchema.parse(response.data)
        },
        onSuccess: () => invalidateProductImages(queryClient, productId),
    })
}

/** Marca una imagen existente como portada (PUT .../images/{imageId}/cover). */
export function useSetProductImageCover(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (imageId: number) => {
            await apiClient.put(`/api/products/${productId}/images/${imageId}/cover`)
        },
        onSuccess: () => invalidateProductImages(queryClient, productId),
    })
}

/** Reemplaza el archivo de una imagen por otra URL (PUT .../images/{imageId}/replace). */
export function useReplaceProductImage(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: { imageId: number; storageDiskId: number; url: string }) => {
            const response = await apiClient.put(
                `/api/products/${productId}/images/${input.imageId}/replace`,
                { storageDiskId: input.storageDiskId, url: input.url },
            )
            return productImageImportResultSchema.parse(response.data)
        },
        onSuccess: () => invalidateProductImages(queryClient, productId),
    })
}

/** Elimina (soft delete) una imagen del producto (DELETE /api/product-images/{imageId}). */
export function useDeleteProductImage(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (imageId: number) => {
            await apiClient.delete(`/api/product-images/${imageId}`)
        },
        onSuccess: () => invalidateProductImages(queryClient, productId),
    })
}

// --- Multimedia: archivos adjuntos por URL (ecom_product_media) -----------

function invalidateProductMedia(queryClient: ReturnType<typeof useQueryClient>, productId: string | undefined) {
    queryClient.invalidateQueries({ queryKey: ["product-details", productId, "media"] })
}

type AddProductAttachmentsInput = {
    storageDiskId: number
    attachments: { url: string; type: string }[]
}

/** Alta masiva de archivos adjuntos por URL (POST /api/products/{id}/attachments/bulk). */
export function useAddProductAttachments(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: AddProductAttachmentsInput) => {
            const response = await apiClient.post(`/api/products/${productId}/attachments/bulk`, input)
            return productAttachmentImportResponseSchema.parse(response.data)
        },
        onSuccess: () => invalidateProductMedia(queryClient, productId),
    })
}

/** Reemplaza el archivo de un adjunto por otra URL (PUT .../attachments/{fileId}/replace). */
export function useReplaceProductAttachment(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: { fileId: number; storageDiskId: number; url: string; type: string }) => {
            const response = await apiClient.put(
                `/api/products/${productId}/attachments/${input.fileId}/replace`,
                { storageDiskId: input.storageDiskId, url: input.url, type: input.type },
            )
            return productAttachmentImportResultSchema.parse(response.data)
        },
        onSuccess: () => invalidateProductMedia(queryClient, productId),
    })
}

/** Elimina (soft delete) un adjunto del producto (DELETE .../attachments/{fileId}). */
export function useDeleteProductAttachment(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (fileId: number) => {
            await apiClient.delete(`/api/products/${productId}/attachments/${fileId}`)
        },
        onSuccess: () => invalidateProductMedia(queryClient, productId),
    })
}

// --- Multimedia: videos por URL (ecom_product_videos) --------------------

/** Alta masiva de videos por URL (POST /api/products/{id}/videos/bulk). */
export function useAddProductVideos(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: { storageDiskId: number; urls: string[] }) => {
            const response = await apiClient.post(`/api/products/${productId}/videos/bulk`, input)
            return productVideoImportResponseSchema.parse(response.data)
        },
        onSuccess: () => invalidateProductMedia(queryClient, productId),
    })
}

/** Reemplaza el archivo de un video por otra URL (PUT .../videos/{videoId}/replace). */
export function useReplaceProductVideo(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: { videoId: number; storageDiskId: number; url: string }) => {
            const response = await apiClient.put(
                `/api/products/${productId}/videos/${input.videoId}/replace`,
                { storageDiskId: input.storageDiskId, url: input.url },
            )
            return productVideoImportResultSchema.parse(response.data)
        },
        onSuccess: () => invalidateProductMedia(queryClient, productId),
    })
}

/** Elimina (soft delete) un video del producto (DELETE /api/product-videos/{videoId}). */
export function useDeleteProductVideo(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (videoId: number) => {
            await apiClient.delete(`/api/product-videos/${videoId}`)
        },
        onSuccess: () => invalidateProductMedia(queryClient, productId),
    })
}

// --- Inventario: movimientos manuales -------------------------------------

export type StockWarehouseOption = { id: number; name: string; branchId: number; branchName: string }

/**
 * useStockWarehouseOptions alimenta el selector de ubicación del formulario de
 * movimiento manual: cada almacén con el nombre de su sucursal. Se cachea aparte
 * (no depende del producto) y solo corre cuando el formulario está abierto.
 */
export function useStockWarehouseOptions(enabled = true) {
    return useQuery({
        queryKey: ["stock-warehouse-options"],
        enabled,
        staleTime: 5 * 60_000,
        queryFn: async (): Promise<StockWarehouseOption[]> => {
            const [warehousesResponse, branchesResponse] = await Promise.all([
                apiClient.get("/api/warehouses", { params: { pageSize: 100 } }),
                apiClient.get("/api/branches", { params: { pageSize: 100 } }),
            ])
            const warehouses = paginatedWarehousesResponseSchema.parse(warehousesResponse.data).warehouses
            const branches = paginatedBranchesResponseSchema.parse(branchesResponse.data).branches
            const branchNames = new Map(branches.map((branch) => [branch.id, branch.name]))

            return warehouses
                .map((warehouse) => ({
                    id: warehouse.id,
                    name: warehouse.name,
                    branchId: warehouse.branchId,
                    branchName: branchNames.get(warehouse.branchId) ?? `Sucursal ${warehouse.branchId}`,
                }))
                .sort((a, b) => a.branchName.localeCompare(b.branchName) || a.name.localeCompare(b.name))
        },
    })
}

export type ManualStockMovementType = "in" | "out" | "adjustment"

type CreateStockMovementInput = {
    branchId: number
    warehouseId: number
    movementType: ManualStockMovementType
    /** in/out: piezas que entran/salen. adjustment: cantidad final. */
    quantity: number
}

/**
 * useCreateStockMovement registra un movimiento manual de inventario
 * (POST /api/products/{id}/details/inventory/movements): el core actualiza la
 * existencia de la ubicación y deja el movimiento en el historial en una sola
 * transacción. Refresca la sección Inventario y su historial paginado.
 */
export function useCreateStockMovement(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: CreateStockMovementInput) => {
            await apiClient.post(`/api/products/${productId}/details/inventory/movements`, input)
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "inventory"] })
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "inventory/movements"] })
        },
    })
}

// --- Números de parte alternativos ----------------------------------------

type AddAlternatePartNumberInput = { partNumber: string; brandId: number; type: string }

/** Agrega un número de parte alternativo (POST /api/product-part-numbers). */
export function useAddAlternatePartNumber(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: AddAlternatePartNumberInput) => {
            await apiClient.post("/api/product-part-numbers", {
                productId: Number(productId),
                partNumber: input.partNumber,
                brandId: input.brandId,
                type: input.type,
            })
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "part-numbers"] })
        },
    })
}

/** Quita un número de parte alternativo (DELETE /api/products/{id}/part-numbers/{pn}). */
export function useDeleteAlternatePartNumber(productId: string | undefined) {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (partNumber: string) => {
            await apiClient.delete(
                `/api/products/${productId}/part-numbers/${encodeURIComponent(partNumber)}`,
            )
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ["product-details", productId, "part-numbers"] })
        },
    })
}

/** Resultado de la validación de un borrador antes de mandarlo al PATCH. */
export type CardEditorValidation<TPatch> =
    | { ok: true; patch: TPatch }
    | { ok: false; message: string }

/**
 * useCardEditor centraliza el ciclo de edición inline de una card del detalle:
 * toggle, borrador local, validación y guardado. Lo comparten las secciones
 * General y Atributos. `submit` normalmente es `mutation.mutateAsync`.
 */
export function useCardEditor<TDraft, TPatch>(config: {
    seed: () => TDraft
    isSaving: boolean
    validate: (draft: TDraft) => CardEditorValidation<TPatch>
    submit: (patch: TPatch) => Promise<unknown>
    onReset?: () => void
    fallbackErrorMessage?: string
}) {
    const [isEditing, setIsEditing] = useState(false)
    const [draft, setDraft] = useState<TDraft>(config.seed)
    const [error, setError] = useState<string | null>(null)

    return {
        isEditing,
        isSaving: config.isSaving,
        draft,
        setDraft,
        error,
        start() {
            setDraft(config.seed())
            setError(null)
            config.onReset?.()
            setIsEditing(true)
        },
        cancel() {
            setIsEditing(false)
            setError(null)
            config.onReset?.()
        },
        async save() {
            const result = config.validate(draft)
            if (!result.ok) {
                setError(result.message)
                return
            }
            setError(null)
            try {
                await config.submit(result.patch)
                setIsEditing(false)
            } catch (submitError) {
                setError(
                    getServerErrorMessage(
                        submitError,
                        config.fallbackErrorMessage ?? "No se pudieron guardar los cambios.",
                    ),
                )
            }
        },
    }
}

// El árbol de categorías (useCategoryTree / CategoryNode) vive en @/lib/categories;
// se re-exporta al final de este archivo para no romper imports existentes.

/**
 * useBrandOptions alimenta el selector de marca de la sección Clasificación. Se
 * cachea aparte (no depende del producto) y con staleTime alto porque el
 * catálogo cambia poco.
 */
export function useBrandOptions(enabled = true) {
    return useQuery({
        queryKey: ["brand-options"],
        enabled,
        staleTime: 5 * 60_000,
        queryFn: async (): Promise<BrandOption[]> => {
            const response = await apiClient.get("/api/brands/options")
            return brandOptionsResponseSchema.parse(response.data).brands
        },
    })
}

export { useCategoryTree, type CategoryNode } from "@/lib/categories"

/** Formatea una fecha ISO del API al formato local corto. "—" si no hay valor. */
export function formatDate(value?: string | null, withTime = false): string {
    if (!value) {
        return "—"
    }

    const date = new Date(value)
    if (Number.isNaN(date.getTime())) {
        return value
    }

    return date.toLocaleString("es-MX", {
        year: "numeric",
        month: "short",
        day: "2-digit",
        ...(withTime ? { hour: "2-digit", minute: "2-digit" } : {}),
    })
}

/** Formatea un monto decimal (llega como string desde MySQL) con su divisa. */
export function formatAmount(amount: string, symbol?: string | null, code?: string | null): string {
    const parsed = Number(amount)
    const formatted = Number.isFinite(parsed)
        ? parsed.toLocaleString("es-MX", { minimumFractionDigits: 2, maximumFractionDigits: 2 })
        : amount

    return `${symbol ?? ""}${formatted}${code ? ` ${code}` : ""}`
}

export function formatFileSize(bytes: number): string {
    if (bytes <= 0) {
        return "—"
    }
    if (bytes < 1024) {
        return `${bytes} B`
    }
    if (bytes < 1024 * 1024) {
        return `${(bytes / 1024).toFixed(1)} KB`
    }
    return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}
