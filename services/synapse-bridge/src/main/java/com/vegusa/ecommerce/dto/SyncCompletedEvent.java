package com.vegusa.ecommerce.dto;

public record SyncCompletedEvent(
        SourceSystem source,
        int totalRecord,
        int pages,
        // Cuándo empezó a leerse la fuente (epoch en milisegundos).
        long startedAt
) {
}
