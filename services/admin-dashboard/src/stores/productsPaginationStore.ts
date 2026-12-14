import { create } from "zustand"

export type ProductSortColumn = "sku" | "partNumber" | "name" | "brand" | "stock" | "price"
export type SortDirection = "asc" | "desc"

export const ALL_FILTER = "all"

/** Filtros del listado: los ids van como string (valor de <Select>) o ALL_FILTER. */
export type ProductFilters = {
    brandId: string
    sourceId: string
    connectionId: string
    noImage: boolean
    /** "in" = con stock, "out" = sin stock. */
    stock: string
}

const EMPTY_FILTERS: ProductFilters = {
    brandId: ALL_FILTER,
    sourceId: ALL_FILTER,
    connectionId: ALL_FILTER,
    noImage: false,
    stock: ALL_FILTER,
}

type ProductsPaginationState = {
    offset: number
    pageSize: number
    sortBy: ProductSortColumn | null
    sortDir: SortDirection
    search: string
    filters: ProductFilters
    setOffset: (offset: number) => void
    setPageSize: (pageSize: number) => void
    setSearch: (search: string) => void
    toggleSort: (column: ProductSortColumn) => void
    setFilters: (filters: Partial<ProductFilters>) => void
    clearFilters: () => void
    reset: () => void
}

const DEFAULT_PAGE_SIZE = 10

export const useProductsPaginationStore = create<ProductsPaginationState>((set, get) => ({
    offset: 0,
    pageSize: DEFAULT_PAGE_SIZE,
    sortBy: null,
    sortDir: "asc",
    search: "",
    filters: EMPTY_FILTERS,
    setOffset: (offset) => set({ offset: Math.max(0, offset) }),
    setPageSize: (pageSize) => set({ pageSize: pageSize > 0 ? pageSize : DEFAULT_PAGE_SIZE, offset: 0 }),
    setSearch: (search) => set({ search, offset: 0 }),
    setFilters: (filters) => set({ filters: { ...get().filters, ...filters }, offset: 0 }),
    clearFilters: () => set({ filters: EMPTY_FILTERS, offset: 0 }),
    // Ciclo de 3 estados por columna: sin ordenar -> asc -> desc -> sin ordenar.
    // Cambiar a otra columna siempre arranca en asc.
    toggleSort: (column) => {
        const { sortBy, sortDir } = get()

        if (sortBy !== column) {
            set({ sortBy: column, sortDir: "asc", offset: 0 })
            return
        }

        if (sortDir === "asc") {
            set({ sortDir: "desc", offset: 0 })
            return
        }

        set({ sortBy: null, sortDir: "asc", offset: 0 })
    },
    reset: () => set({ offset: 0, pageSize: DEFAULT_PAGE_SIZE, sortBy: null, sortDir: "asc", search: "", filters: EMPTY_FILTERS }),
}))
