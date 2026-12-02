import { useState } from "react"

import { useListingStores, useOfficialStores } from "@/lib/meli-official-stores"
import type { SyncListing } from "@/lib/schemas/product-details"

export const NO_STORE = "none"
// Máximo de publicaciones que el core consulta en una sola petición.
const LOOKUP_LIMIT = 200

/**
 * Tienda oficial de una conexión de MercadoLibre para un producto. La tienda
 * elegida arranca en la que ya comparten sus publicaciones, para que al volver a
 * publicar no se pierda.
 */
export function useProductOfficialStore(connectionId: number | null, listings: SyncListing[]) {
    const published = listings.filter((listing) => listing.externalId).slice(0, LOOKUP_LIMIT)
    const stores = useOfficialStores(connectionId)
    const current = useListingStores(connectionId, published.map((listing) => listing.id))
    const [choice, setChoice] = useState<string | null>(null)

    const currentIds = new Set(
        published.map((listing) => {
            const info = current.data?.get(listing.id)
            return info?.known && info.officialStoreId != null ? String(info.officialStoreId) : NO_STORE
        }),
    )
    const shared = currentIds.size === 1 ? [...currentIds][0] : NO_STORE
    const value = choice ?? shared
    const selected = stores.data?.find((store) => String(store.id) === value)

    return {
        connectionId,
        published,
        stores,
        current,
        value,
        setValue: setChoice,
        selected,
        /** Tienda con la que publicar; undefined = sin tienda. */
        publishStoreId: selected?.id,
    }
}

export type ProductOfficialStoreState = ReturnType<typeof useProductOfficialStore>
