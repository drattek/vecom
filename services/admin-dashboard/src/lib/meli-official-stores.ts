import { useQuery } from "@tanstack/react-query"
import { z } from "zod"

import { apiClient } from "@/lib/api"

/** Máximo de publicaciones por lote de asignación (lo valida también el core). */
export const OFFICIAL_STORE_BATCH_LIMIT = 100
// El lote se envía en bloques para mostrar avance y no exceder los timeouts.
const CHUNK_SIZE = 20

const officialStoreSchema = z.object({
    id: z.number(),
    name: z.string(),
    status: z.string(),
})

const listingStoreSchema = z.object({
    listingId: z.number(),
    known: z.boolean(),
    officialStoreId: z.number().nullish(),
})

const assignResultSchema = z.object({
    listingId: z.number(),
    externalId: z.string().nullish(),
    outcome: z.enum(["assigned", "unchanged", "skipped", "error"]),
    message: z.string().nullish(),
})

export type OfficialStore = z.infer<typeof officialStoreSchema>
export type ListingStore = z.infer<typeof listingStoreSchema>
export type AssignResult = z.infer<typeof assignResultSchema>

const basePath = (connectionId: number) => `/api/channel-connections/${connectionId}/mercadolibre/official-stores`

export function useOfficialStores(connectionId: number | null) {
    return useQuery({
        queryKey: ["meli-official-stores", connectionId],
        enabled: connectionId !== null,
        staleTime: 5 * 60_000,
        retry: false,
        queryFn: async () => {
            const response = await apiClient.get(basePath(connectionId!), { timeout: 60_000 })
            return z.object({ stores: z.array(officialStoreSchema) }).parse(response.data).stores
        },
    })
}

/** Tienda actual (leída en vivo de MercadoLibre) de las publicaciones visibles. */
export function useListingStores(connectionId: number | null, listingIds: number[]) {
    return useQuery({
        queryKey: ["meli-listing-stores", connectionId, listingIds],
        enabled: connectionId !== null && listingIds.length > 0,
        staleTime: 60_000,
        retry: false,
        queryFn: async () => {
            const response = await apiClient.get(`${basePath(connectionId!)}/listings`, {
                params: { listingIds: listingIds.join(",") },
                timeout: 90_000,
            })
            const parsed = z.object({ listings: z.array(listingStoreSchema) }).parse(response.data)
            return new Map(parsed.listings.map((l) => [l.listingId, l]))
        },
    })
}

const readStatusSchema = z.object({ total: z.number(), unread: z.number() })
const readBatchSchema = z.object({
    processed: z.number(),
    unresolved: z.number(),
    nextAfterId: z.number(),
    done: z.boolean(),
})

/** Cuántas publicaciones de la conexión aún no tienen su tienda guardada (el filtro no las puede clasificar). */
export function useStoreReadStatus(connectionId: number) {
    return useQuery({
        queryKey: ["meli-store-read-status", connectionId],
        retry: false,
        queryFn: async () => {
            const response = await apiClient.get(`${basePath(connectionId)}/read-status`)
            return readStatusSchema.parse(response.data)
        },
    })
}

/**
 * Lee de MercadoLibre y guarda la tienda de las publicaciones de la conexión,
 * bloque por bloque (solo las pendientes, o todas).
 */
export async function readOfficialStores(
    connectionId: number,
    onlyUnread: boolean,
    onProgress: (processed: number) => void,
) {
    let afterId = 0
    let processed = 0
    let unresolved = 0
    for (;;) {
        const response = await apiClient.post(
            `${basePath(connectionId)}/read`,
            { afterId, onlyUnread },
            { timeout: 180_000 },
        )
        const batch = readBatchSchema.parse(response.data)
        processed += batch.processed
        unresolved += batch.unresolved
        onProgress(processed)
        if (batch.done) return { processed, unresolved }
        afterId = batch.nextAfterId
    }
}

/**
 * Asigna la tienda a las publicaciones, bloque por bloque. Si un bloque falla
 * completo (red, token...) se lanza el error: lo ya enviado queda aplicado y
 * repetir el lote es seguro porque lo que ya está en la tienda no se reenvía.
 */
export async function assignOfficialStore(
    connectionId: number,
    officialStoreId: number,
    listingIds: number[],
    onProgress: (results: AssignResult[]) => void,
) {
    const results: AssignResult[] = []
    for (let start = 0; start < listingIds.length; start += CHUNK_SIZE) {
        const response = await apiClient.post(
            `${basePath(connectionId)}/assign`,
            { officialStoreId, listingIds: listingIds.slice(start, start + CHUNK_SIZE) },
            { timeout: 180_000 },
        )
        results.push(...z.object({ results: z.array(assignResultSchema) }).parse(response.data).results)
        onProgress([...results])
    }
    return results
}
