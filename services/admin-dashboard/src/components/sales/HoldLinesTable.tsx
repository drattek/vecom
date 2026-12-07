import { Link } from "react-router-dom"

import { useAuth } from "@/auth/AuthContext"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { formatDateTime } from "@/lib/dashboard"
import { HOLD_REASONS, type HoldLine } from "@/lib/stock-holds"

/** Ventas que apartan stock. showItem agrega SKU y título (líneas sin vincular). */
export function HoldLinesTable({ lines, showItem = false }: { lines: HoldLine[]; showItem?: boolean }) {
    const { can } = useAuth()
    const canOpenSale = can("sales.view")

    return (
        <Table containerClassName="overflow-x-auto">
            <TableHeader>
                <TableRow>
                    <TableHead>Fecha</TableHead>
                    <TableHead>Folio</TableHead>
                    <TableHead>Conexión</TableHead>
                    {showItem ? <TableHead>Producto de la venta</TableHead> : null}
                    <TableHead>Piezas</TableHead>
                    <TableHead>Motivo</TableHead>
                </TableRow>
            </TableHeader>
            <TableBody>
                {lines.map((line, index) => (
                    <TableRow key={`${line.saleId}-${index}`}>
                        <TableCell className="whitespace-nowrap text-muted-foreground">
                            {formatDateTime(line.orderedAt)}
                        </TableCell>
                        <TableCell className="whitespace-nowrap">
                            {canOpenSale ? (
                                <Link className="underline underline-offset-2" to={`/sales/${line.saleId}`}>
                                    {line.folio}
                                </Link>
                            ) : (
                                line.folio
                            )}
                        </TableCell>
                        <TableCell>{`${line.connectionName} (${line.channelName})`}</TableCell>
                        {showItem ? (
                            <TableCell>{[line.sku, line.title].filter(Boolean).join(" · ") || "—"}</TableCell>
                        ) : null}
                        <TableCell className="tabular-nums">{line.quantity.toLocaleString("es-MX")}</TableCell>
                        <TableCell>
                            {HOLD_REASONS[line.reason] ?? line.reason}
                            {line.releasesAt ? (
                                <span className="block text-xs text-muted-foreground">
                                    Se libera el {formatDateTime(line.releasesAt)}
                                </span>
                            ) : null}
                        </TableCell>
                    </TableRow>
                ))}
            </TableBody>
        </Table>
    )
}
