import { getServerErrorMessage } from "@/lib/api"
import { useSaveSalesSyncSettings } from "@/lib/sales"

const INTERVAL_OPTIONS = [15, 30, 60, 120, 240, 360, 720, 1440]

function intervalLabel(minutes: number): string {
    return minutes % 60 === 0 ? `${minutes / 60} h` : `${minutes} min`
}

type SalesSyncSettingsProps = {
    enabled: boolean
    intervalMinutes: number
}

/** Interruptor e intervalo de la sincronización automática. Solo para administradores. */
export function SalesSyncSettings({ enabled, intervalMinutes }: SalesSyncSettingsProps) {
    const save = useSaveSalesSyncSettings()
    // Un valor fijado por variable de entorno puede no estar en la lista.
    const options = INTERVAL_OPTIONS.includes(intervalMinutes)
        ? INTERVAL_OPTIONS
        : [...INTERVAL_OPTIONS, intervalMinutes].sort((a, b) => a - b)
    // Mientras se guarda se muestra lo elegido.
    const shown = save.isPending && save.variables ? save.variables : { enabled, intervalMinutes }

    return (
        <div className="mt-2 flex flex-wrap items-center gap-x-4 gap-y-2">
            <label className="flex items-center gap-2 text-sm font-medium text-foreground">
                <input
                    type="checkbox"
                    className="size-4 accent-primary"
                    checked={shown.enabled}
                    disabled={save.isPending}
                    onChange={(event) => save.mutate({ enabled: event.target.checked, intervalMinutes })}
                />
                Sincronización automática
            </label>
            <label className="flex items-center gap-2 text-sm text-muted-foreground">
                Cada
                <select
                    className="h-8 rounded-lg border border-input bg-background px-2 text-sm text-foreground"
                    value={shown.intervalMinutes}
                    disabled={save.isPending}
                    onChange={(event) => save.mutate({ enabled, intervalMinutes: Number(event.target.value) })}
                >
                    {options.map((minutes) => (
                        <option key={minutes} value={minutes}>
                            {intervalLabel(minutes)}
                        </option>
                    ))}
                </select>
            </label>
            {save.isError ? (
                <p className="w-full text-xs text-destructive" role="alert">
                    {getServerErrorMessage(save.error, "No se pudo guardar la configuración.")}
                </p>
            ) : null}
        </div>
    )
}
