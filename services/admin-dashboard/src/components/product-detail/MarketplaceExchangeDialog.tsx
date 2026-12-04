import { Button } from "@/components/ui/button"
import {
    Dialog,
    DialogContent,
    DialogDescription,
    DialogFooter,
    DialogHeader,
    DialogTitle,
    DialogTrigger,
} from "@/components/ui/dialog"
import type { MarketplaceExchange } from "@/lib/schemas/product-details"
import { useState } from "react"

function prettyJson(raw: string): string {
    try {
        return JSON.stringify(JSON.parse(raw), null, 2)
    } catch {
        return raw
    }
}

/**
 * Muestra la petición que el marketplace rechazó y su respuesta, para
 * copiarlas y enviarlas a soporte del marketplace.
 */
export function MarketplaceExchangeDialog({ exchange, sku }: { exchange: MarketplaceExchange; sku: string }) {
    const [copyMessage, setCopyMessage] = useState<string | null>(null)
    const endpoint = `${exchange.method} ${exchange.url}`
    const request = prettyJson(exchange.request)
    const response = prettyJson(exchange.response)
    const requestId = exchange.requestId || "no enviado por el marketplace"

    async function copy() {
        const report = [
            `SKU: ${sku}`,
            `Petición: ${endpoint}`,
            `Identificador de la solicitud (x-request-id): ${requestId}`,
            `Fecha y hora (UTC): ${exchange.occurredAt}`,
            "",
            "JSON enviado:",
            request,
            "",
            `Respuesta (HTTP ${exchange.statusCode}):`,
            response,
        ].join("\n")
        try {
            await navigator.clipboard.writeText(report)
            setCopyMessage("Copiado.")
        } catch {
            setCopyMessage("No se pudo copiar; selecciona el texto y cópialo a mano.")
        }
    }

    return (
        <Dialog onOpenChange={() => setCopyMessage(null)}>
            <DialogTrigger render={<Button size="sm" variant="outline" />}>Ver detalle para soporte</DialogTrigger>
            <DialogContent className="max-w-3xl">
                <DialogHeader>
                    <DialogTitle>Petición rechazada por el marketplace</DialogTitle>
                    <DialogDescription>
                        SKU {sku} · {endpoint}
                    </DialogDescription>
                    <p className="break-all text-xs text-muted-foreground">
                        Identificador de la solicitud (x-request-id): {requestId}
                        <br />
                        Fecha y hora (UTC): {exchange.occurredAt}
                    </p>
                </DialogHeader>
                <div className="flex min-h-0 flex-col gap-3 overflow-y-auto">
                    <ExchangeBlock title="JSON enviado" content={request} />
                    <ExchangeBlock title={`Respuesta (HTTP ${exchange.statusCode})`} content={response} />
                </div>
                <DialogFooter className="sm:items-center">
                    {copyMessage ? <p className="text-xs text-muted-foreground">{copyMessage}</p> : null}
                    <Button size="sm" onClick={copy}>
                        Copiar todo
                    </Button>
                </DialogFooter>
            </DialogContent>
        </Dialog>
    )
}

function ExchangeBlock({ title, content }: { title: string; content: string }) {
    return (
        <section className="flex flex-col gap-1">
            <h3 className="text-sm font-medium">{title}</h3>
            <pre className="whitespace-pre-wrap break-all rounded-md border bg-muted p-3 text-xs">{content}</pre>
        </section>
    )
}
