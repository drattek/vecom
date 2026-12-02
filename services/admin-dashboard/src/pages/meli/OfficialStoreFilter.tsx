import { useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { Loader2Icon } from "lucide-react"

import { Can } from "@/auth/Can"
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
import { readOfficialStores, useOfficialStores, useStoreReadStatus } from "@/lib/meli-official-stores"

export const ANY_STORE = "any"

type Props = {
    connectionId: number
    value: string
    onChange: (value: string) => void
    reading: boolean
    onReadingChange: (reading: boolean) => void
}

/** Filtro de publicaciones por tienda oficial y lectura de las tiendas desde MercadoLibre. */
export function OfficialStoreFilter({ connectionId, value, onChange, reading, onReadingChange }: Props) {
    const queryClient = useQueryClient()
    const stores = useOfficialStores(connectionId)
    const status = useStoreReadStatus(connectionId)
    const [processed, setProcessed] = useState(0)
    const [message, setMessage] = useState<{ text: string; isError: boolean } | null>(null)

    const items = [
        { value: ANY_STORE, label: "Todas las tiendas" },
        { value: "none", label: "Sin tienda oficial" },
        ...(stores.data ?? []).map((s) => ({ value: String(s.id), label: s.name })),
        { value: "unread", label: "Tienda sin leer" },
    ]
    const unread = status.data?.unread ?? 0

    async function read(onlyUnread: boolean) {
        setMessage(null)
        setProcessed(0)
        onReadingChange(true)
        try {
            const result = await readOfficialStores(connectionId, onlyUnread, setProcessed)
            setMessage({
                text:
                    `Tiendas leídas: ${result.processed - result.unresolved} publicaciones.` +
                    (result.unresolved > 0 ? ` MercadoLibre no reportó ${result.unresolved}.` : ""),
                isError: false,
            })
        } catch (err) {
            setMessage({ text: getServerErrorMessage(err, "La lectura se interrumpió."), isError: true })
        } finally {
            onReadingChange(false)
            for (const key of ["meli-store-read-status", "meli-listings", "meli-listing-stores"]) {
                void queryClient.invalidateQueries({ queryKey: [key] })
            }
        }
    }

    return (
        <div className="mt-2 flex flex-wrap items-center gap-2 text-sm">
            <Select value={value} onValueChange={(v) => onChange(v ?? ANY_STORE)} items={items}>
                <SelectTrigger className="w-64" aria-label="Filtrar por tienda oficial">
                    <SelectValue />
                </SelectTrigger>
                <SelectContent align="start">
                    <SelectGroup>
                        {items.map((s) => (
                            <SelectItem key={s.value} value={s.value}>
                                {s.label}
                            </SelectItem>
                        ))}
                    </SelectGroup>
                </SelectContent>
            </Select>

            {status.data ? (
                <span className={unread > 0 ? "text-amber-700 dark:text-amber-400" : "text-muted-foreground"}>
                    {unread > 0
                        ? `${unread.toLocaleString("es-MX")} de ${status.data.total.toLocaleString("es-MX")} publicaciones sin leer su tienda: el filtro no las clasifica.`
                        : "Todas las publicaciones tienen su tienda leída."}
                </span>
            ) : null}
            {status.isError ? (
                <span className="text-destructive">
                    {getServerErrorMessage(status.error, "No se pudo consultar el avance de lectura.")}
                </span>
            ) : null}

            <Can any={["channel_listings.resync"]}>
                {unread > 0 ? (
                    <Button size="sm" disabled={reading} onClick={() => void read(true)}>
                        Leer pendientes
                    </Button>
                ) : null}
                <Button
                    size="sm"
                    variant="outline"
                    disabled={reading}
                    title="Vuelve a leer todas, por si cambiaron de tienda directamente en MercadoLibre"
                    onClick={() => void read(false)}
                >
                    Releer todas
                </Button>
            </Can>

            {reading ? (
                <span className="flex items-center gap-1.5 text-muted-foreground">
                    <Loader2Icon className="size-4 animate-spin" />
                    Leyendo... {processed.toLocaleString("es-MX")} publicaciones. No cierres esta vista.
                </span>
            ) : null}
            {message ? (
                <span role="status" className={message.isError ? "text-destructive" : "text-muted-foreground"}>
                    {message.text}
                </span>
            ) : null}
        </div>
    )
}
