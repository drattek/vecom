import { z } from "zod"

const text = z.string().nullable()

export const questionSchema = z.object({
    id: z.number(),
    connectionId: z.number(),
    connectionName: z.string(),
    itemExternalId: z.string(),
    itemTitle: text,
    itemPermalink: text,
    productId: z.number().nullable(),
    productSku: text,
    status: z.string(),
    questionText: text,
    answerText: text,
    askedAt: z.string(),
    answeredAt: text,
})

export const paginatedQuestionsSchema = z.object({
    total: z.number(),
    offset: z.number(),
    pageSize: z.number(),
    questions: z.array(questionSchema),
})
