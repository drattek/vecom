import { useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { Loader2Icon, StoreIcon } from "lucide-react"

import { Can } from "@/auth/Can"
import {
    AlertDialog,
    AlertDialogAction,
    AlertDialogCancel,
    AlertDialogContent,
    AlertDialogDescription,
    AlertDialogFooter,
    AlertDialogHeader,
    AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import { Button } from "@/components/ui/button"
import {
    Select,
    SelectContent,
    SelectGroup,
    SelectItem,
    SelectTrigger,
    SelectValue,
} from "@/components/ui/select"
import { getServerErrorMessage } from "@/lib/api"
import {
    assignOfficialStore,
    OFFICIAL_STORE_BATCH_LIMIT,
    useOfficialStores,
    type AssignResult,
} from "@/lib/meli-official-stores"
import type { ListingViewRow } from "@/lib/schemas/channel-listings-view"

type Progress = { done: number; total: number }
type Report = { storeName: string; results: AssignResult[]; rows: Map<number, ListingViewRow>; error?: string }

type Props = {
    connectionId: number
    targetStoreId: string
    onTargetStoreChange: (storeId: string) => void
    selected: Map<number, ListingViewRow>
    onRemoveSelected: (listingIds: number[]) => void
    running: boolean
    onRunningChange: (running: boolean) => void
}

/** Tiendas oficiales de la conexión y asignación por lotes de lo seleccionado. */
export function OfficialStorePanel({
    connectionId,
    targetStoreId,
    onTargetStoreChange,
    selected,
    onRemoveSelected,
    running,
    onRunningChange,
}: Props) {
    const queryClient = useQueryClient()
    const stores = useOfficialStores(connectionId)
    const [confirming, setConfirming] = useState(false)
    const [progress, setProgress] = useState<Progress | null>(null)
    const [report, setReport] = useState<Report | null>(null)

    const list = stores.data ?? []
    const storeItems = list.map((s) => ({
        value: String(s.id),
        label: s.status === "active" ? s.name : `${s.name} (${s.status})`,
    }))
    const target = list.find((s) => String(s.id) === targetStoreId)

    async function run() {
        if (!target) return
        const rows = new Map(selected)
        const ids = [...rows.keys()]
        let results: AssignResult[] = []
        let error: string | undefined
        setReport(null)
        setProgress({ done: 0, total: ids.length })
        onRunningChange(true)
        try {
            await assignOfficialStore(connectionId, target.id, ids, (partial) => {
                results = partial
                setProgress({ done: partial.length, total: ids.length })
            })
        } catch (err) {
            error = getServerErrorMessage(err, "El lote se interrumpió.")
        } finally {
            setProgress(null)
            onRunningChange(false)
        }
        setReport({ storeName: target.name, results, rows, error })
        // Lo que falló o no se llegó a enviar queda seleccionado para reintentar.
        onRemoveSelected(results.filter((r) => r.outcome !== "error").map((r) => r.listingId))
        for (const key of ["meli-listing-stores", "meli-listings", "meli-listing-history", "meli-store-read-status"]) {
            void queryClient.invalidateQueries({ queryKey: [key] })
        }
    }

    const count = (outcome: AssignResult["outcome"]) => report?.results.filter((r) => r.outcome === outcome).length ?? 0
    const problems = report?.results.filter((r) => r.outcome === "error" || r.outcome === "skipped") ?? []

    return (
        <div className="mt-3 rounded-lg border border-border p-3">
            <div className="flex flex-wrap items-center gap-2 text-sm">
                <StoreIcon className="size-4 text-muted-foreground" />
                <span className="font-medium">Tiendas oficiales de la cuenta:</span>
                {stores.isLoading ? <span className="text-muted-foreground">consultando MercadoLibre...</span> : null}
                {stores.isError ? (
                    <>
                        <span className="text-destructive">
                            {getServerErrorMessage(stores.error, "No se pudieron consultar.")}
                        </span>
                        <Button size="sm" variant="outline" onClick={() => void stores.refetch()}>
                            Reintentar
                        </Button>
                    </>
                ) : null}
                {stores.data && list.length === 0 ? (
                    <span className="text-muted-foreground">esta cuenta no tiene tiendas oficiales.</span>
                ) : null}
                {list.map((s) => (
                    <span key={s.id} className="rounded-full bg-muted px-2 py-0.5 text-xs">
                        {s.name} <span className="font-mono text-muted-foreground">#{s.id}</span>
                        {s.status !== "active" ? <span className="text-amber-600"> · {s.status}</span> : null}
                    </span>
                ))}
            </div>

            {list.length > 0 ? (
                <Can any={["channel_listings.resync"]}>
                    <div className="mt-3 flex flex-wrap items-center gap-2 text-sm">
                        <span className="tabular-nums">
                            {selected.size} de {OFFICIAL_STORE_BATCH_LIMIT} publicaciones seleccionadas
                        </span>
                        <Select
                            value={targetStoreId}
                            onValueChange={(value) => onTargetStoreChange(value ?? "")}
                            items={storeItems}
                            disabled={running}
                        >
                            <SelectTrigger className="w-64" aria-label="Tienda oficial destino">
                                <SelectValue placeholder="Elige la tienda destino" />
                            </SelectTrigger>
                            <SelectContent align="start">
                                <SelectGroup>
                                    {storeItems.map((s) => (
                                        <SelectItem key={s.value} value={s.value}>
                                            {s.label}
                                        </SelectItem>
                                    ))}
                                </SelectGroup>
                            </SelectContent>
                        </Select>
                        <Button size="sm" disabled={running || !target || selected.size === 0} onClick={() => setConfirming(true)}>
                            Asignar tienda
                        </Button>
                        <Button
                            size="sm"
                            variant="ghost"
                            disabled={running || selected.size === 0}
                            onClick={() => onRemoveSelected([...selected.keys()])}
                        >
                            Quitar selección
                        </Button>
                        {progress ? (
                            <span className="flex items-center gap-1.5 text-muted-foreground">
                                <Loader2Icon className="size-4 animate-spin" />
                                Asignando {progress.done} de {progress.total}... no cierres esta vista.
                            </span>
                        ) : null}
                    </div>
                </Can>
            ) : null}

            {report ? (
                <div className="mt-3 text-sm" role="status">
                    <p>
                        {report.storeName}: {count("assigned")} asignadas, {count("unchanged")} ya estaban,{" "}
                        {count("skipped")} omitidas, {count("error")} con error
                        {report.rows.size > report.results.length
                            ? `, ${report.rows.size - report.results.length} sin enviar`
                            : ""}
                        .
                    </p>
                    {report.error ? <p className="text-destructive">{report.error}</p> : null}
                    {problems.length > 0 ? (
                        <ul className="mt-1 max-h-32 space-y-0.5 overflow-auto text-xs">
                            {problems.map((p) => (
                                <li key={p.listingId} className={p.outcome === "error" ? "text-destructive" : "text-muted-foreground"}>
                                    <span className="font-mono">
                                        {report.rows.get(p.listingId)?.sku} {p.externalId}
                                    </span>
                                    : {p.message}
                                </li>
                            ))}
                        </ul>
                    ) : null}
                </div>
            ) : null}

            <AlertDialog open={confirming} onOpenChange={setConfirming}>
                <AlertDialogContent>
                    <AlertDialogHeader>
                        <AlertDialogTitle>Asignar tienda oficial</AlertDialogTitle>
                        <AlertDialogDescription>
                            Se cambiará en MercadoLibre la tienda oficial de {selected.size} publicaciones a{" "}
                            {target?.name} (#{target?.id}).
                        </AlertDialogDescription>
                    </AlertDialogHeader>
                    <AlertDialogFooter>
                        <AlertDialogCancel>Cancelar</AlertDialogCancel>
                        <AlertDialogAction onClick={() => void run()}>Asignar</AlertDialogAction>
                    </AlertDialogFooter>
                </AlertDialogContent>
            </AlertDialog>
        </div>
    )
}
