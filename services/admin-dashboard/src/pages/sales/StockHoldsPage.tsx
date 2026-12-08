import { useState } from "react"
import { ChevronDownIcon, ChevronRightIcon } from "lucide-react"
import { Link } from "react-router-dom"

import { useAuth } from "@/auth/AuthContext"
import { PageHeader } from "@/components/PageHeader"
import { HoldLinesTable } from "@/components/sales/HoldLinesTable"
import { StockHoldPushPanel } from "@/components/sales/StockHoldPushPanel"
import { getServerErrorMessage } from "@/lib/api"
import { useStockHoldsReport } from "@/lib/stock-holds"

const units = (value: number) => value.toLocaleString("es-MX")

export function StockHoldsPage() {
    const report = useStockHoldsReport()
    const { can } = useAuth()
    const [open, setOpen] = useState<number | null>(null)
    const products = report.data?.products ?? []
    const unlinked = report.data?.unlinked ?? []

    return (
        <main className="flex min-h-0 flex-1 flex-col overflow-hidden p-2">
            <PageHeader>
                <p>Stock apartado</p>
            </PageHeader>

            <section className="flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto p-4">
                <div>
                    <Link className="text-sm text-muted-foreground underline underline-offset-2" to="/sales">
                        Volver a Ventas
                    </Link>
                    <h2 className="mt-1 text-xl font-semibold text-foreground">Stock apartado</h2>
                    <p className="mt-1 text-sm text-muted-foreground">
                        Piezas vendidas que todavía no se entregan.
                    </p>
                </div>

                <StockHoldPushPanel />

                {report.isLoading ? <p className="text-sm text-muted-foreground">Calculando…</p> : null}
                {report.isError ? (
                    <p className="text-sm text-destructive">
                        {getServerErrorMessage(report.error, "No se pudo calcular el stock apartado.")}
                    </p>
                ) : null}

                {report.data ? (
                    <>
                        <div className="rounded-lg border border-border">
                            <div className="grid grid-cols-[1fr_5rem_5rem_5rem] gap-2 border-b border-border px-3 py-2 text-xs font-medium text-muted-foreground">
                                <span>Producto ({units(products.length)})</span>
                                <span className="text-right">Existencia</span>
                                <span className="text-right">Apartado</span>
                                <span className="text-right">Disponible</span>
                            </div>
                            {products.length === 0 ? (
                                <p className="px-3 py-4 text-sm text-muted-foreground">No hay stock apartado.</p>
                            ) : null}
                            {products.map((product) => {
                                const expanded = open === product.productId
                                return (
                                    <div key={product.productId} className="border-b border-border last:border-b-0">
                                        <button
                                            type="button"
                                            aria-expanded={expanded}
                                            onClick={() => setOpen(expanded ? null : product.productId)}
                                            className="grid w-full grid-cols-[1fr_5rem_5rem_5rem] items-center gap-2 px-3 py-2 text-left text-sm hover:bg-muted/50"
                                        >
                                            <span className="flex min-w-0 items-center gap-1">
                                                {expanded ? <ChevronDownIcon className="size-4 shrink-0" /> : <ChevronRightIcon className="size-4 shrink-0" />}
                                                <span className="truncate">{product.sku} · {product.name}</span>
                                            </span>
                                            <span className="text-right tabular-nums">{units(product.stock)}</span>
                                            <span className="text-right tabular-nums">{units(product.reserved)}</span>
                                            <span className={`text-right tabular-nums ${product.reserved > product.stock ? "text-destructive" : ""}`}>
                                                {units(product.available)}
                                            </span>
                                        </button>
                                        {expanded ? (
                                            <div className="flex flex-col gap-2 bg-muted/30 px-3 py-2">
                                                {product.reserved > product.stock ? (
                                                    <p className="text-sm text-destructive">
                                                        Hay más piezas vendidas que en existencia.
                                                    </p>
                                                ) : null}
                                                <HoldLinesTable lines={product.lines} />
                                                {can("products.view") ? (
                                                    <Link
                                                        className="self-start text-sm underline underline-offset-2"
                                                        to={`/products/${product.productId}`}
                                                    >
                                                        Ver producto
                                                    </Link>
                                                ) : null}
                                            </div>
                                        ) : null}
                                    </div>
                                )
                            })}
                        </div>

                        {unlinked.length > 0 ? (
                            <div className="flex flex-col gap-2">
                                <h3 className="text-sm font-semibold text-foreground">
                                    Ventas sin producto vinculado ({units(unlinked.length)})
                                </h3>
                                <p className="text-sm text-muted-foreground">
                                    No apartan stock porque no se encontró el producto en el catálogo.
                                </p>
                                <HoldLinesTable lines={unlinked} showItem />
                            </div>
                        ) : null}
                    </>
                ) : null}
            </section>
        </main>
    )
}
