import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { z } from "zod"

import { apiClient } from "@/lib/api"

// Stock apartado por ventas sin entregar (ADR 0014). El cálculo es del core.

const holdLineSchema = z.object({
    saleId: z.number(),
    connectionName: z.string(),
    channelName: z.string(),
    folio: z.string(),
    orderedAt: z.string(),
    paymentStatus: z.string(),
    shippingStatus: z.string(),
    sku: z.string().nullable(),
    title: z.string().nullable(),
    quantity: z.number(),
    reason: z.string(),
    releasesAt: z.string().nullable(),
})

const productHoldsSchema = z.object({
    reserved: z.number(),
    lines: z.array(holdLineSchema),
})

const holdsReportSchema = z.object({
    products: z.array(z.object({
        productId: z.number(),
        sku: z.string(),
        name: z.string(),
        stock: z.number(),
        reserved: z.number(),
        available: z.number(),
        lines: z.array(holdLineSchema),
    })),
    unlinked: z.array(holdLineSchema),
})

export type HoldLine = z.infer<typeof holdLineSchema>

export const HOLD_REASONS: Record<string, string> = {
    to_ship: "Por enviar",
    pending_payment: "Pago pendiente",
    in_transit: "En camino",
    awaiting_stock_sync: "Entregado, espera sincronización de stock",
    not_delivered: "No entregado",
    to_be_agreed: "Entrega por acordar",
    unknown: "Estado desconocido",
}

export function useProductStockHolds(productId: string | undefined) {
    return useQuery({
        queryKey: ["product-details", productId, "inventory/holds"],
        enabled: Boolean(productId),
        retry: false,
        queryFn: async () => {
            const response = await apiClient.get(`/api/products/${productId}/details/inventory/holds`)
            return productHoldsSchema.parse(response.data)
        },
    })
}

export function useStockHoldsReport() {
    return useQuery({
        queryKey: ["sales", "stock-holds"],
        retry: false,
        queryFn: async () => {
            const response = await apiClient.get("/api/sales/stock-holds")
            return holdsReportSchema.parse(response.data)
        },
    })
}

const pushStatusSchema = z.object({
    enabled: z.boolean(),
    pending: z.number(),
    failed: z.number(),
    lastError: z.string().nullable(),
})

const PUSH_KEY = ["sales", "stock-holds", "push"]

export function useStockHoldPush() {
    return useQuery({
        queryKey: PUSH_KEY,
        retry: false,
        refetchInterval: 30_000,
        queryFn: async () => {
            const response = await apiClient.get("/api/sales/stock-holds/push")
            return pushStatusSchema.parse(response.data)
        },
    })
}

export function useSetStockHoldPush() {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (enabled: boolean) => {
            const response = await apiClient.put("/api/sales/stock-holds/push", { enabled })
            return pushStatusSchema.parse(response.data)
        },
        onSuccess: (status) => queryClient.setQueryData(PUSH_KEY, status),
    })
}
