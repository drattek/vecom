import { useState, type FormEvent } from "react"

import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { getServerErrorMessage } from "@/lib/api"
import { useScheduleSummaryDemo, useSummaryDemoOptions } from "@/lib/notifications"

function formatTime(value: string, timeZone: string): string {
    return new Date(value).toLocaleTimeString("es-MX", { hour: "2-digit", minute: "2-digit", timeZone })
}

/** Demostración del resumen diario para el usuario y la hora elegidos. Solo para administradores. */
export function SummaryDemoSection() {
    const { data, isError, error } = useSummaryDemoOptions()
    const schedule = useScheduleSummaryDemo()
    const [userId, setUserId] = useState("")
    const [time, setTime] = useState("")

    function handleSubmit(event: FormEvent) {
        event.preventDefault()
        schedule.mutate({ userId: Number(userId), time })
    }

    return (
        <section className="mt-8 max-w-xl shrink-0 border-t border-border pt-6">
            <h3 className="text-base font-semibold text-foreground">Probar el resumen diario</h3>
            <p className="mt-1 text-sm text-muted-foreground">
                Envía, solo al usuario elegido y a la hora indicada, una demo con las pausas por falta de stock de las
                últimas 72 horas. No cambia el resumen real ni su hora.
            </p>

            {isError ? (
                <p className="mt-3 text-sm text-destructive">
                    {getServerErrorMessage(error, "No se pudieron obtener los datos de la demo.")}
                </p>
            ) : null}

            {data && data.users.length === 0 ? (
                <p className="mt-3 text-sm text-muted-foreground">
                    Ningún usuario puede recibir el resumen todavía. Debe vincular Telegram, tener las notificaciones
                    encendidas, elegir el resumen en Mi perfil y contar con el permiso.
                </p>
            ) : null}

            {data && data.users.length > 0 ? (
                <form className="mt-4 flex flex-wrap items-end gap-3" onSubmit={handleSubmit}>
                    <div className="space-y-2">
                        <Label htmlFor="demo-user">Usuario</Label>
                        <select
                            id="demo-user"
                            required
                            className="h-8 w-56 rounded-lg border border-input bg-background px-2 text-sm text-foreground"
                            value={userId}
                            onChange={(event) => setUserId(event.target.value)}
                        >
                            <option value="">Selecciona un usuario</option>
                            {data.users.map((user) => (
                                <option key={user.id} value={user.id}>
                                    {user.username}
                                    {user.telegramUsername ? ` (@${user.telegramUsername})` : ""}
                                </option>
                            ))}
                        </select>
                    </div>
                    <div className="space-y-2">
                        <Label htmlFor="demo-time">Hora de hoy ({data.timezone})</Label>
                        <Input
                            id="demo-time"
                            type="time"
                            required
                            className="w-40"
                            value={time}
                            onChange={(event) => setTime(event.target.value)}
                        />
                    </div>
                    <Button type="submit" variant="outline" disabled={schedule.isPending}>
                        Programar demo
                    </Button>
                </form>
            ) : null}

            {schedule.isError ? (
                <p className="mt-3 text-sm text-destructive" role="alert">
                    {getServerErrorMessage(schedule.error, "No se pudo programar la demo.")}
                </p>
            ) : null}

            {data && data.pending.length > 0 ? (
                <div className="mt-3 text-sm text-muted-foreground" role="status">
                    <ul className="space-y-1">
                        {data.pending.map((demo) => (
                            <li key={demo.userId}>
                                Pendiente: {demo.username} a las {formatTime(demo.scheduledFor, data.timezone)}
                            </li>
                        ))}
                    </ul>
                    <p className="mt-1 text-xs">
                        Puede tardar un minuto más en llegar. Un reinicio o despliegue descarta las demos pendientes.
                    </p>
                </div>
            ) : null}
        </section>
    )
}
