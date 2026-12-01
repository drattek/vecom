import { useState } from "react"
import { ExternalLinkIcon, SearchIcon } from "lucide-react"
import { Link, useSearchParams } from "react-router-dom"

import { useAuth } from "@/auth/AuthContext"
import { PageHeader } from "@/components/PageHeader"
import { TablePagination } from "@/components/TablePagination"
import { StatusBadge } from "@/components/sales/StatusBadge"
import { SyncPanel } from "@/components/sync/SyncPanel"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { getServerErrorMessage } from "@/lib/api"
import { formatDateTime } from "@/lib/dashboard"
import {
    QUESTION_STATUS,
    useQuestions,
    useQuestionsSyncStatus,
    useRequestQuestionsSync,
    useSaveQuestionsSyncSettings,
} from "@/lib/questions"

const ALL = "all"
const DEFAULT_STATUS = "unanswered"
const DEFAULT_PAGE_SIZE = 25
const COLUMNS = 4
const SYNC_INTERVAL_OPTIONS = [5, 10, 15, 30, 60, 120, 240, 720, 1440]

const STATUS_ITEMS = [
    { value: ALL, label: "Todos los estados" },
    ...Object.entries(QUESTION_STATUS).map(([value, { label }]) => ({ value, label })),
]

function FilterSelect({ label, items, value, onChange }: {
    label: string
    items: { value: string; label: string }[]
    value: string
    onChange: (value: string) => void
}) {
    return (
        <Select items={items} value={value} onValueChange={(next) => onChange(String(next ?? ALL))}>
            <SelectTrigger aria-label={label}>
                <SelectValue />
            </SelectTrigger>
            <SelectContent>
                <SelectGroup>
                    {items.map((item) => (
                        <SelectItem key={item.value} value={item.value}>{item.label}</SelectItem>
                    ))}
                </SelectGroup>
            </SelectContent>
        </Select>
    )
}

export function QuestionsPage() {
    // Los filtros viven en la URL para conservarlos al volver a la página.
    const [params, setParams] = useSearchParams()
    const read = (key: string) => params.get(key) ?? ""
    const offset = Math.max(0, Number(params.get("offset")) || 0)
    const pageSize = Number(params.get("pageSize")) || DEFAULT_PAGE_SIZE
    // Sin filtro en la URL se muestran las pendientes; "all" las muestra todas.
    const status = read("status") || DEFAULT_STATUS
    const [searchDraft, setSearchDraft] = useState(read("search"))
    const { can } = useAuth()

    const update = (changes: Record<string, string>) => {
        setParams((current) => {
            const next = new URLSearchParams(current)
            // Cambiar un filtro regresa a la primera página.
            if (!("offset" in changes)) next.delete("offset")
            for (const [key, value] of Object.entries(changes)) {
                // "all" solo se guarda en status, cuyo valor ausente es otro.
                if (value && (value !== ALL || key === "status")) next.set(key, value)
                else next.delete(key)
            }
            return next
        }, { replace: true })
    }

    const syncStatus = useQuestionsSyncStatus()
    const requestSync = useRequestQuestionsSync()
    const saveSyncSettings = useSaveQuestionsSyncSettings()
    const connections = syncStatus.data?.connections ?? []
    const revision = connections.map((c) => c.lastFinishedAt ?? "").join("|")

    const questions = useQuestions(
        {
            connectionId: read("connectionId") || undefined,
            status: status === ALL ? undefined : status,
            search: read("search") || undefined,
        },
        offset,
        pageSize,
        revision,
    )
    const rows = questions.data?.questions ?? []

    const connectionItems = [
        { value: ALL, label: "Todas las conexiones" },
        ...connections.map((c) => ({ value: String(c.connectionId), label: c.connectionName })),
    ]

    return (
        <main className="flex min-h-0 flex-1 flex-col overflow-hidden p-2">
            <PageHeader>
                <p>Ventas / Preguntas</p>
            </PageHeader>

            <section className="flex min-h-0 flex-1 flex-col overflow-hidden p-4">
                <h2 className="text-xl font-semibold text-foreground">Preguntas</h2>
                <p className="mt-1 text-sm text-muted-foreground">
                    Preguntas de compradores en MercadoLibre. Solo consulta: se responden en MercadoLibre.
                </p>

                {syncStatus.data ? (
                    <SyncPanel
                        enabled={syncStatus.data.enabled}
                        intervalMinutes={syncStatus.data.intervalMinutes}
                        connections={connections}
                        sync={requestSync}
                        saveSettings={saveSyncSettings}
                        syncPermission="questions.sync"
                        intervalOptions={SYNC_INTERVAL_OPTIONS}
                        emptyText="No hay conexiones activas de MercadoLibre."
                    />
                ) : null}
                {syncStatus.isError ? (
                    <p className="mt-2 text-sm text-destructive">
                        {getServerErrorMessage(syncStatus.error, "No se pudo consultar el estado de la sincronización.")}
                    </p>
                ) : null}

                <div className="mt-3 flex shrink-0 flex-wrap items-center gap-2">
                    <form
                        className="relative w-full sm:w-72"
                        onSubmit={(event) => {
                            event.preventDefault()
                            update({ search: searchDraft.trim() })
                        }}
                    >
                        <SearchIcon className="absolute top-1/2 left-2 size-4 -translate-y-1/2 text-muted-foreground" />
                        <Input
                            className="pl-8"
                            aria-label="Buscar preguntas"
                            placeholder="Pregunta, publicación o SKU (Enter)"
                            maxLength={100}
                            value={searchDraft}
                            onChange={(event) => setSearchDraft(event.target.value)}
                        />
                    </form>
                    <FilterSelect label="Estado" items={STATUS_ITEMS} value={status}
                        onChange={(value) => update({ status: value })} />
                    <FilterSelect label="Conexión" items={connectionItems} value={read("connectionId") || ALL}
                        onChange={(value) => update({ connectionId: value })} />
                </div>

                {questions.isError ? (
                    <p className="mt-2 text-sm text-destructive">
                        {getServerErrorMessage(questions.error, "No se pudieron consultar las preguntas.")}
                    </p>
                ) : null}

                <Table containerClassName="mt-3 min-h-0 flex-1 overflow-auto">
                    <TableHeader>
                        <TableRow>
                            <TableHead>Fecha</TableHead>
                            <TableHead>Publicación</TableHead>
                            <TableHead>Pregunta y respuesta</TableHead>
                            <TableHead>Estado</TableHead>
                        </TableRow>
                    </TableHeader>
                    <TableBody>
                        {questions.isLoading ? (
                            <TableRow>
                                <TableCell colSpan={COLUMNS} className="text-center text-muted-foreground">
                                    Cargando preguntas...
                                </TableCell>
                            </TableRow>
                        ) : null}
                        {questions.isSuccess && rows.length === 0 ? (
                            <TableRow>
                                <TableCell colSpan={COLUMNS} className="text-center text-muted-foreground">
                                    {status === DEFAULT_STATUS && !read("search")
                                        ? "No hay preguntas sin responder."
                                        : "No se encontraron preguntas."}
                                </TableCell>
                            </TableRow>
                        ) : null}
                        {rows.map((question) => (
                            <TableRow key={question.id} className="align-top">
                                <TableCell className="align-top whitespace-nowrap">
                                    {formatDateTime(question.askedAt)}
                                </TableCell>
                                <TableCell className="min-w-56 max-w-72 align-top whitespace-normal">
                                    {question.itemPermalink ? (
                                        <a
                                            href={question.itemPermalink}
                                            target="_blank"
                                            rel="noreferrer"
                                            className="font-medium text-primary underline-offset-2 hover:underline"
                                        >
                                            {question.itemTitle ?? question.itemExternalId}
                                            <ExternalLinkIcon className="ml-1 inline size-3" />
                                        </a>
                                    ) : (
                                        <span className="font-medium">{question.itemTitle ?? question.itemExternalId}</span>
                                    )}
                                    <div className="text-xs text-muted-foreground">
                                        {question.productSku === null ? (
                                            "Sin vincular al catálogo"
                                        ) : question.productId !== null && can("products.view") ? (
                                            <Link to={`/products/${question.productId}`} className="text-primary hover:underline">
                                                SKU {question.productSku}
                                            </Link>
                                        ) : (
                                            `SKU ${question.productSku}`
                                        )}
                                    </div>
                                    <div className="text-xs text-muted-foreground">{question.connectionName}</div>
                                </TableCell>
                                <TableCell className="min-w-80 align-top whitespace-normal">
                                    <p className="break-words whitespace-pre-line">
                                        {question.questionText ?? "Texto no disponible"}
                                    </p>
                                    {question.answerText ? (
                                        <div className="mt-2 border-l-2 border-border pl-2 text-muted-foreground">
                                            <p className="break-words whitespace-pre-line">{question.answerText}</p>
                                            {question.answeredAt ? (
                                                <p className="mt-0.5 text-xs">Respondida: {formatDateTime(question.answeredAt)}</p>
                                            ) : null}
                                        </div>
                                    ) : null}
                                </TableCell>
                                <TableCell className="align-top">
                                    <StatusBadge statuses={QUESTION_STATUS} value={question.status} />
                                </TableCell>
                            </TableRow>
                        ))}
                    </TableBody>
                </Table>

                <TablePagination
                    offset={offset}
                    pageSize={pageSize}
                    total={questions.data?.total ?? 0}
                    onOffsetChange={(next) => update({ offset: next > 0 ? String(next) : "" })}
                    onPageSizeChange={(next) => update({ pageSize: String(next) })}
                />
            </section>
        </main>
    )
}
