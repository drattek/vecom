import { PageHeader } from "@/components/PageHeader.tsx";
import { Can } from "@/auth/Can"
import { TablePagination } from "@/components/TablePagination";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { apiClient, getServerErrorMessage } from "@/lib/api";
import { useBrandOptions, useChannelConnections } from "@/lib/product-detail";
import { exportProductsToExcel } from "@/lib/products-export";
import { paginatedProductsResponseSchema } from "@/lib/schemas/products";
import { sourcesResponseSchema } from "@/lib/schemas/publications-report";
import { ALL_FILTER, useProductsPaginationStore } from "@/stores/productsPaginationStore";
import { useQuery, keepPreviousData } from "@tanstack/react-query";
import { DownloadIcon, FileSpreadsheetIcon, Loader2Icon, SearchIcon, XIcon } from "lucide-react";
import { useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import { ChannelBadges, ProductSKULink, ProductThumbnail, SortableTableHead, TableLoadingOverlay } from "@/components/products/ProductTableHelpers";
import { formatPrice } from "@/components/products/ProductTableHelpers";

type FilterOption = { label: string; value: string }

function FilterSelect({ label, className, items, value, onChange }: {
    label: string
    className: string
    items: FilterOption[]
    value: string
    onChange: (value: string) => void
}) {
    return (
        <Select items={items} value={value} onValueChange={(next) => onChange(next ?? ALL_FILTER)}>
            <SelectTrigger className={className} aria-label={label}>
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
    )
}

export function ProductsPage() {
    const navigate = useNavigate()
    const offset = useProductsPaginationStore((state) => state.offset)
    const pageSize = useProductsPaginationStore((state) => state.pageSize)
    const sortBy = useProductsPaginationStore((state) => state.sortBy)
    const sortDir = useProductsPaginationStore((state) => state.sortDir)
    const search = useProductsPaginationStore((state) => state.search)
    const setOffset = useProductsPaginationStore((state) => state.setOffset)
    const setPageSize = useProductsPaginationStore((state) => state.setPageSize)
    const setSearch = useProductsPaginationStore((state) => state.setSearch)
    const toggleSort = useProductsPaginationStore((state) => state.toggleSort)
    const filters = useProductsPaginationStore((state) => state.filters)
    const setFilters = useProductsPaginationStore((state) => state.setFilters)
    const clearFilters = useProductsPaginationStore((state) => state.clearFilters)

    const { data: brands } = useBrandOptions()
    const { data: connections } = useChannelConnections()
    const { data: sources } = useQuery({
        queryKey: ["report-sources"],
        staleTime: 60_000,
        queryFn: async () => {
            const response = await apiClient.get("/api/sources", { params: { offset: 0, pageSize: 100 } })
            return sourcesResponseSchema.parse(response.data).sources
        },
    })

    const toItems = (allLabel: string, options: { id: number; name: string }[] = []): FilterOption[] => [
        { label: allLabel, value: ALL_FILTER },
        ...options.map((option) => ({ label: option.name, value: String(option.id) })),
    ]

    // Los mismos parámetros alimentan la tabla y el Excel.
    const filterParams: Record<string, string | number | boolean> = {}
    if (filters.brandId !== ALL_FILTER) filterParams.brandId = Number(filters.brandId)
    if (filters.sourceId !== ALL_FILTER) filterParams.sourceId = Number(filters.sourceId)
    if (filters.connectionId !== ALL_FILTER) filterParams.publishedConnectionId = Number(filters.connectionId)
    if (filters.noImage) filterParams.noImage = true
    if (filters.stock !== ALL_FILTER) filterParams.stock = filters.stock
    const filtered = Object.keys(filterParams).length > 0
    const listParams = {
        ...filterParams,
        ...(sortBy ? { sortBy, sortDir } : {}),
        ...(search ? { search } : {}),
    }

    const [exporting, setExporting] = useState(false)
    const [exportError, setExportError] = useState<string | null>(null)

    async function handleExport() {
        setExporting(true)
        setExportError(null)
        try {
            await exportProductsToExcel(listParams, "productos")
        } catch (exportErr) {
            setExportError(getServerErrorMessage(exportErr, "No se pudo exportar el Excel."))
        } finally {
            setExporting(false)
        }
    }

    const [searchInput, setSearchInput] = useState(search)

    useEffect(() => {
        const timer = setTimeout(() => {
            const trimmed = searchInput.trim()
            if (trimmed !== search) {
                setSearch(trimmed)
            }
        }, 300)

        return () => clearTimeout(timer)
    }, [searchInput, search, setSearch])

    const { data, isLoading, isFetching, isError, error } = useQuery({
        queryKey: ["products", offset, pageSize, sortBy, sortDir, search, filters],
        placeholderData: keepPreviousData,
        queryFn: async () => {
            const response = await apiClient.get("/api/products", {
                params: { offset, pageSize, ...listParams }
            });

            return paginatedProductsResponseSchema.parse(response.data);
        }
    })

    const products = data?.products ?? []
    const total = data?.total ?? 0

    return (
        <main className="flex min-h-0 flex-1 flex-col overflow-hidden p-2">
            <PageHeader>
                <p>Productos</p>
            </PageHeader>

            <section className="flex min-h-0 flex-1 flex-col overflow-hidden p-4">
                <div className="flex w-full shrink-0 items-center gap-3">
                    <div className="relative w-full max-w-sm">
                        <SearchIcon className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
                        <Input
                            value={searchInput}
                            onChange={(event) => setSearchInput(event.target.value)}
                            placeholder="Buscar por SKU, número de parte o nombre"
                            aria-label="Buscar producto"
                            className="px-8"
                        />
                        {searchInput ? (
                            <button
                                type="button"
                                onClick={() => {
                                    setSearchInput("")
                                    setSearch("")
                                }}
                                aria-label="Borrar búsqueda"
                                className="absolute right-1.5 top-1/2 flex size-5 -translate-y-1/2 items-center justify-center rounded-sm text-muted-foreground outline-none hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring/50"
                            >
                                <XIcon className="size-4" />
                            </button>
                        ) : null}
                    </div>
                    <div className="ml-auto flex items-center gap-3">
                        {isFetching && !isLoading ? (
                            <span className="flex items-center gap-1.5 text-sm text-muted-foreground">
                                <Loader2Icon className="size-4 animate-spin" />
                                Actualizando...
                            </span>
                        ) : null}
                        <Button variant="outline" size="sm" onClick={() => void handleExport()} disabled={exporting || total === 0}>
                            {exporting ? <Loader2Icon className="animate-spin" /> : <DownloadIcon />}
                            {exporting ? "Exportando…" : "Exportar Excel"}
                        </Button>
                        <Can any={["products_bulk_update.view"]}>
                            <Button variant="outline" size="sm" onClick={() => navigate("/products/bulk-update")}>
                                <FileSpreadsheetIcon />
                                Actualización masiva
                            </Button>
                        </Can>
                    </div>
                </div>

                <div className="mt-3 flex shrink-0 flex-wrap items-center gap-2">
                    <FilterSelect
                        label="Filtrar por marca"
                        className="w-48"
                        items={toItems("Todas las marcas", brands)}
                        value={filters.brandId}
                        onChange={(brandId) => setFilters({ brandId })}
                    />
                    <FilterSelect
                        label="Filtrar por source"
                        className="w-44"
                        items={toItems("Todos los sources", sources)}
                        value={filters.sourceId}
                        onChange={(sourceId) => setFilters({ sourceId })}
                    />
                    <FilterSelect
                        label="Filtrar por conexión donde está publicado"
                        className="w-56"
                        items={[
                            { label: "Publicado en: cualquiera", value: ALL_FILTER },
                            ...(connections ?? []).map((connection) => ({ label: `Publicado en: ${connection.name}`, value: String(connection.id) })),
                        ]}
                        value={filters.connectionId}
                        onChange={(connectionId) => setFilters({ connectionId })}
                    />
                    <FilterSelect
                        label="Filtrar por stock"
                        className="w-40"
                        items={[
                            { label: "Con y sin stock", value: ALL_FILTER },
                            { label: "Con stock", value: "in" },
                            { label: "Sin stock", value: "out" },
                        ]}
                        value={filters.stock}
                        onChange={(stock) => setFilters({ stock })}
                    />
                    <label className="flex items-center gap-2 text-sm">
                        <input
                            type="checkbox"
                            className="size-4 accent-primary"
                            checked={filters.noImage}
                            onChange={(event) => setFilters({ noImage: event.target.checked })}
                        />
                        Sin imagen
                    </label>
                    {filtered ? (
                        <Button variant="ghost" size="sm" onClick={clearFilters}>
                            <XIcon />
                            Limpiar filtros
                        </Button>
                    ) : null}
                </div>

                {exportError ? <p className="mt-2 text-sm text-destructive">{exportError}</p> : null}

                {isError ? (
                    <p className="mt-2 text-sm text-destructive">
                        Error al obtener los productos: {error instanceof Error ? error.message : "Error desconocido"}
                    </p>
                ) : null}

                <div className="relative mt-4 min-h-0 flex-1">
                    <Table containerClassName="h-full overflow-auto">
                        <TableHeader>
                            <TableRow>
                                <TableHead className="w-16"></TableHead>
                                <SortableTableHead label="SKU" column="sku" sortBy={sortBy} sortDir={sortDir} onSort={toggleSort} />
                                <SortableTableHead label="Número de parte" column="partNumber" sortBy={sortBy} sortDir={sortDir} onSort={toggleSort} />
                                <SortableTableHead label="Nombre" column="name" sortBy={sortBy} sortDir={sortDir} onSort={toggleSort} />
                                <SortableTableHead label="Marca" column="brand" sortBy={sortBy} sortDir={sortDir} onSort={toggleSort} />
                                <SortableTableHead label="Stock" column="stock" sortBy={sortBy} sortDir={sortDir} onSort={toggleSort} />
                                <SortableTableHead label="Precio" column="price" sortBy={sortBy} sortDir={sortDir} onSort={toggleSort} />
                                <TableHead>Canales</TableHead>
                            </TableRow>
                        </TableHeader>
                        <TableBody>
                            {isLoading && products.length === 0 ? (
                                <TableRow>
                                    <TableCell colSpan={8} className="text-center text-muted-foreground">
                                        Cargando productos...
                                    </TableCell>
                                </TableRow>
                            ) : null}

                            {!isLoading && products.length === 0 ? (
                                <TableRow>
                                    <TableCell colSpan={8} className="text-center text-muted-foreground">
                                        {search || filtered
                                            ? "No hay productos que coincidan con la búsqueda o los filtros."
                                            : "No se encontraron productos."}
                                    </TableCell>
                                </TableRow>
                            ) : null}

                            {products.map((product) => (
                                <TableRow key={product.id}>
                                    <TableCell>
                                        <ProductThumbnail src={product.imageUrl} alt={product.name} />
                                    </TableCell>
                                    <TableCell>
                                        <ProductSKULink productId={product.id} sku={product.sku} />
                                    </TableCell>
                                    <TableCell>{product.partNumber}</TableCell>
                                    <TableCell>{product.name}</TableCell>
                                    <TableCell>{product.brandName ?? "—"}</TableCell>
                                    <TableCell className="tabular-nums">{product.totalStock}</TableCell>
                                    <TableCell className="tabular-nums whitespace-nowrap">
                                        {product.price ? formatPrice(product.price) : "—"}
                                    </TableCell>
                                    <TableCell>
                                        <ChannelBadges channels={product.channels} />
                                    </TableCell>
                                </TableRow>
                            ))}
                        </TableBody>
                    </Table>

                    <TableLoadingOverlay show={isFetching && !isLoading} />
                </div>

                <TablePagination
                    offset={offset}
                    pageSize={pageSize}
                    total={total}
                    onOffsetChange={setOffset}
                    onPageSizeChange={setPageSize}
                />
            </section>
        </main>
    )
}
