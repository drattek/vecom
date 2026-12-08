import { useState } from "react"

import { useAuth } from "@/auth/AuthContext"
import { Button } from "@/components/ui/button"
import { getServerErrorMessage } from "@/lib/api"
import { useSetStockHoldPush, useStockHoldPush } from "@/lib/stock-holds"

/** Estado del envío del disponible a los canales; solo admin lo activa. */
export function StockHoldPushPanel() {
    const { isAdmin } = useAuth()
    const status = useStockHoldPush()
    const setPush = useSetStockHoldPush()
    const [confirming, setConfirming] = useState(false)

    if (status.isError) {
        return (
            <p className="text-sm text-destructive">
                {getServerErrorMessage(status.error, "No se pudo consultar el envío a canales.")}
            </p>
        )
    }
    if (!status.data) return null
    const { enabled, pending, failed, lastError } = status.data

    const change = () => {
        setPush.mutate(!enabled, { onSettled: () => setConfirming(false) })
    }

    return (
        <div className="flex flex-col gap-2 rounded-lg border border-border px-3 py-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
                <p className="text-sm text-foreground">
                    <span className="font-medium">Envío a canales: {enabled ? "activado" : "apagado"}.</span>{" "}
                    {enabled
                        ? "Los canales reciben la existencia menos lo apartado."
                        : "Los canales reciben la existencia sin restar lo apartado."}
                </p>
                {isAdmin && !confirming ? (
                    <Button variant="outline" size="sm" onClick={() => setConfirming(true)}>
                        {enabled ? "Apagar" : "Activar"}
                    </Button>
                ) : null}
            </div>
            {confirming ? (
                <div className="flex flex-wrap items-center gap-2">
                    <p className="text-sm text-muted-foreground">
                        {enabled
                            ? "Los canales volverán a recibir la existencia completa, incluidas las piezas ya vendidas."
                            : "En los próximos minutos se actualizará el stock publicado de los productos con piezas apartadas. Puede pausar publicaciones que queden en 0."}
                    </p>
                    <Button size="sm" disabled={setPush.isPending} onClick={change}>
                        Confirmar
                    </Button>
                    <Button variant="ghost" size="sm" disabled={setPush.isPending} onClick={() => setConfirming(false)}>
                        Cancelar
                    </Button>
                </div>
            ) : null}
            {setPush.isError ? (
                <p className="text-sm text-destructive">
                    {getServerErrorMessage(setPush.error, "No se pudo cambiar el envío.")}
                </p>
            ) : null}
            {pending > 0 ? (
                <p className="text-sm text-muted-foreground">Productos por enviar: {pending}.</p>
            ) : null}
            {failed > 0 ? (
                <p className="break-words text-sm text-destructive">
                    Productos con envío fallido, se reintentan solos: {failed}. {lastError}
                </p>
            ) : null}
        </div>
    )
}
