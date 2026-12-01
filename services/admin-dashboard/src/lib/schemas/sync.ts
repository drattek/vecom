import { z } from "zod"

// Estado de las sincronizaciones por conexión (ventas y preguntas).

const date = z.string().nullable()

export const syncConnectionSchema = z.object({
    connectionId: z.number(),
    connectionName: z.string(),
    channelCode: z.string(),
    channelName: z.string(),
    active: z.boolean(),
    running: z.boolean(),
    initialLoadDone: z.boolean(),
    lastStartedAt: date,
    lastFinishedAt: date,
    lastSuccessAt: date,
    lastError: z.string().nullable(),
    lastSavedCount: z.number(),
    lastFailedCount: z.number(),
})

export const syncStatusSchema = z.object({
    enabled: z.boolean(),
    intervalMinutes: z.number(),
    connections: z.array(syncConnectionSchema),
})

export type SyncConnection = z.infer<typeof syncConnectionSchema>
