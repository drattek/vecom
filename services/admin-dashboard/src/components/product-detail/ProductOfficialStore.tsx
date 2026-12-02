import { useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { StoreIcon } from "lucide-react"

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
import { assignOfficialStore, type AssignResult } from "@/lib/meli-official-stores"
import { NO_STORE, type ProductOfficialStoreState } from "@/lib/product-official-store"

export function ProductOfficialStore({ state }: { state: ProductOfficialStoreState }) {
    const { connectionId, published, stores, current, value, setValue, selected } = state
    const queryClient = useQueryClient()
    const [confirming, setConfirming] = useState(false)
    const [assigning, setAssigning] = useState(false)
    const [results, setResults] = useState<AssignResult[]>([])
    const [errorMessage, setErrorMessage] = useState<string | null>(null)

    if (connectionId === null) {
        return null
    }

    const list = stores.data ?? []
    const items = [
        { value: NO_STORE, label: "Sin tienda oficial" },
        ...list.map((s) => ({ value: String(s.id), label: s.status === "active" ? s.name : `${s.name} (${s.status})` })),
    ]
    // Solo se puede mover a una tienda; MercadoLibre no admite dejarla sin tienda desde aquí.
    const pendingMove = selected
        ? published.filter((listing) => current.data?.get(listing.id)?.officialStoreId !== selected.id)
        : []

    function storeName(listingId: number): string {
        if (current.isLoading) return "consultando..."
        const info = current.data?.get(listingId)
        if (!info?.known) return "no disponible"
        if (info.officialStoreId == null) return "Sin tienda oficial"
        return list.find((s) => s.id === info.officialStoreId)?.name ?? `#${info.officialStoreId}`
    }

    async function assign() {
        if (connectionId === null || !selected) return
        setResults([])
        setErrorMessage(null)
        setAssigning(true)
        try {
            await assignOfficialStore(connectionId, selected.id, pendingMove.map((listing) => listing.id), setResults)
        } catch (error) {
            setErrorMessage(getServerErrorMessage(error, "No se pudo asignar la tienda oficial."))
        } finally {
            setAssigning(false)
            for (const key of ["meli-listing-stores", "meli-listings", "meli-listing-history", "meli-store-read-status"]) {
                void queryClient.invalidateQueries({ queryKey: [key] })
            }
        }
    }

    const problems = results.filter((r) => r.outcome === "error" || r.outcome === "skipped")
    const assigned = results.filter((r) => r.outcome === "assigned").length

    return (
        <div className="mb-4 flex flex-col gap-2 rounded-lg border border-border p-3 text-sm">
            <div className="flex flex-wrap items-center gap-2">
                <StoreIcon className="size-4 text-muted-foreground" />
                <span className="font-medium">Tienda oficial</span>
                {stores.isLoading ? <span className="text-muted-foreground">consultando MercadoLibre...</span> : null}
                {stores.data && list.length === 0 ? (
                    <span className="text-muted-foreground">Esta cuenta no tiene tiendas oficiales.</span>
                ) : null}
                {list.length > 0 ? (
                    <Can any={["product_sync.publish", "channel_listings.resync"]}>
                        <Select value={value} onValueChange={(v) => setValue(v ?? NO_STORE)} items={items} disabled={assigning}>
                            <SelectTrigger className="w-64" aria-label="Tienda oficial">
                                <SelectValue />
                            </SelectTrigger>
                            <SelectContent align="start">
                                <SelectGroup>
                                    {items.map((item) => (
                                        <SelectItem key={item.value} value={item.value}>{item.label}</SelectItem>
                                    ))}
                                </SelectGroup>
                            </SelectContent>
                        </Select>
                    </Can>
                ) : null}
                {published.length > 0 && selected ? (
                    <Can any={["channel_listings.resync"]}>
                        <Button size="sm" variant="outline" disabled={assigning || current.isLoading || pendingMove.length === 0}
                            onClick={() => setConfirming(true)}>
                            {assigning ? "Asignando..." : "Asignar a lo publicado"}
                        </Button>
                    </Can>
                ) : null}
            </div>

            {stores.isError ? (
                <p className="text-destructive">
                    {getServerErrorMessage(stores.error, "No se pudieron consultar las tiendas oficiales.")}
                </p>
            ) : null}
            {current.isError ? (
                <p className="text-destructive">
                    {getServerErrorMessage(current.error, "No se pudo consultar la tienda de las publicaciones.")}
                </p>
            ) : null}

            {published.length > 0 ? (
                <ul className="flex max-h-32 flex-col gap-0.5 overflow-auto text-xs text-muted-foreground">
                    {published.map((listing) => (
                        <li key={listing.id}>
                            <span className="font-mono">{listing.externalId}</span>:{" "}
                            <span className="text-foreground">{storeName(listing.id)}</span>
                        </li>
                    ))}
                </ul>
            ) : null}

            {list.length > 0 ? (
                <p className="text-xs text-muted-foreground">
                    La tienda elegida se usa al publicar. Algunas marcas tienen una regla fija (Omniparts siempre en su
                    tienda, Nissan sin tienda) que ignora esta selección al crear la publicación.
                </p>
            ) : null}

            {results.length > 0 ? (
                <p role="status">
                    {assigned} asignadas de {results.length} enviadas.
                </p>
            ) : null}
            {problems.map((p) => (
                <p key={p.listingId} className={p.outcome === "error" ? "text-xs text-destructive" : "text-xs text-muted-foreground"}>
                    <span className="font-mono">{p.externalId}</span>: {p.message}
                </p>
            ))}
            {errorMessage ? <p className="text-destructive">{errorMessage}</p> : null}

            <AlertDialog open={confirming} onOpenChange={setConfirming}>
                <AlertDialogContent>
                    <AlertDialogHeader>
                        <AlertDialogTitle>Asignar tienda oficial</AlertDialogTitle>
                        <AlertDialogDescription>
                            Se cambiará en MercadoLibre la tienda oficial de {pendingMove.length} publicación(es) de este
                            producto a {selected?.name} (#{selected?.id}).
                        </AlertDialogDescription>
                    </AlertDialogHeader>
                    <AlertDialogFooter>
                        <AlertDialogCancel>Cancelar</AlertDialogCancel>
                        <AlertDialogAction onClick={() => void assign()}>Asignar</AlertDialogAction>
                    </AlertDialogFooter>
                </AlertDialogContent>
            </AlertDialog>
        </div>
    )
}
