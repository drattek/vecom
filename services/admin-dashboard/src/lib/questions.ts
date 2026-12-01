import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { apiClient } from "@/lib/api"
import { paginatedQuestionsSchema } from "@/lib/schemas/questions"
import { syncStatusSchema } from "@/lib/schemas/sync"

// Hooks y etiquetas de "Ventas → Preguntas" (ADR 0013).

const TONE_OK = "bg-emerald-500/10 text-emerald-700 dark:text-emerald-400"
const TONE_WAIT = "bg-amber-500/10 text-amber-700 dark:text-amber-400"
const TONE_BAD = "bg-red-500/10 text-red-700 dark:text-red-400"
const TONE_MUTED = "bg-muted text-muted-foreground"

export const QUESTION_STATUS: Record<string, { label: string; tone: string }> = {
    unanswered: { label: "Sin responder", tone: TONE_WAIT },
    answered: { label: "Respondida", tone: TONE_OK },
    closed_unanswered: { label: "Cerrada sin respuesta", tone: TONE_MUTED },
    under_review: { label: "En revisión", tone: TONE_WAIT },
    banned: { label: "Moderada", tone: TONE_BAD },
    deleted: { label: "Eliminada", tone: TONE_MUTED },
    disabled: { label: "Deshabilitada", tone: TONE_MUTED },
    unknown: { label: "Desconocido", tone: TONE_MUTED },
}

export type QuestionsFilters = {
    connectionId?: string
    status?: string
    search?: string
}

/**
 * Estado de la sincronización por conexión. Se consulta seguido mientras hay
 * una corrida en curso.
 */
export function useQuestionsSyncStatus() {
    return useQuery({
        queryKey: ["questions", "sync-status"],
        retry: false,
        refetchInterval: (query) => (query.state.data?.connections.some((c) => c.running) ? 5_000 : 60_000),
        queryFn: async () => {
            const response = await apiClient.get("/api/questions/sync-status")
            return syncStatusSchema.parse(response.data)
        },
    })
}

/** revision cambia cuando termina una corrida, para recargar la lista. */
export function useQuestions(filters: QuestionsFilters, offset: number, pageSize: number, revision: string) {
    return useQuery({
        queryKey: ["questions", "list", filters, offset, pageSize, revision],
        placeholderData: keepPreviousData,
        retry: false,
        queryFn: async () => {
            const response = await apiClient.get("/api/questions", {
                params: { ...filters, offset, pageSize },
                timeout: 30_000,
            })
            return paginatedQuestionsSchema.parse(response.data)
        },
    })
}

/** Activa o apaga la sincronización periódica (solo admin). */
export function useSaveQuestionsSyncSettings() {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (input: { enabled: boolean; intervalMinutes: number }) => {
            await apiClient.put("/api/questions/sync-settings", input)
        },
        onSettled: () => queryClient.invalidateQueries({ queryKey: ["questions", "sync-status"] }),
    })
}

/** "Sincronizar ahora": sin connectionId sincroniza todas las activas. */
export function useRequestQuestionsSync() {
    const queryClient = useQueryClient()
    return useMutation({
        mutationFn: async (connectionId?: number) => {
            await apiClient.post("/api/questions/sync", connectionId ? { connectionId } : {})
        },
        onSettled: () => {
            // La corrida se lanza en segundo plano; se espera un momento para
            // que el estado ya la muestre en curso.
            window.setTimeout(() => {
                queryClient.invalidateQueries({ queryKey: ["questions", "sync-status"] })
            }, 1_000)
        },
    })
}
