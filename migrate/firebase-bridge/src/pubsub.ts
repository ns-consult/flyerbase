// Server code that publishes messages for onMessagePublished functions, with the
// names of @google-cloud/pubsub, over Flyerbase's topics (docs/functions.md,
// "Topics"). Import it from "@flyerbase/firebase-bridge/pubsub".

import { dataAPI, NotSetUp, type Answer, type DataAPIOptions, type Post } from "./data-api.js";

/** Why a message wasn't published. */
export class PubSubError extends Error {
  constructor(
    /** A code of gRPC, as Pub/Sub has them, such as 7 for PERMISSION_DENIED. */
    readonly code: number,
    message: string,
    options?: { cause?: unknown },
  ) {
    super(message, options);
    this.name = "PubSubError";
  }
}

const invalid = 3;
const unavailable = 14;
const codes: Record<number, number> = { 400: invalid, 401: 16, 403: 7, 413: invalid, 503: unavailable };

export interface PubSubMessage {
  /** Any JSON value. Either this or data. */
  json?: unknown;
  data?: Uint8Array;
  attributes?: Record<string, string>;
}

export class Topic {
  constructor(
    readonly name: string,
    private readonly post: Post,
  ) {}

  /** Answers the message's id, once it is stored. */
  async publishMessage(message: PubSubMessage, ...callback: unknown[]): Promise<string> {
    if (callback.some((c) => c !== undefined)) throw new PubSubError(invalid, "publishMessage takes no callback here: it answers a promise");
    for (const [name, value] of Object.entries(message)) {
      if (!["json", "data", "attributes"].includes(name) && value !== undefined) throw new PubSubError(invalid, `a message on Flyerbase has no ${name}`);
    }
    const { json, data, attributes } = message;
    if (data !== undefined && !(data instanceof Uint8Array)) throw new PubSubError(invalid, "a message's data is a Buffer. Any other value goes into json");
    if (json !== undefined && data !== undefined) throw new PubSubError(invalid, "a message has json or data, not both");
    let answer: Answer;
    try {
      answer = await this.post(`/v1/topics/${encodeURIComponent(this.name)}/messages`, { json, data: data && Buffer.from(data).toString("base64"), attributes });
    } catch (err) {
      if (err instanceof NotSetUp) throw err;
      throw new PubSubError(unavailable, `publishing to ${this.name}: ${err instanceof Error ? err.message : String(err)}`, { cause: err });
    }
    const { status, body } = answer;
    if (status !== 201) throw new PubSubError(codes[status] ?? 13, `publishing to ${this.name}: ${status} ${body.error ?? ""}`.trim());
    return body.id!;
  }

  /** The older call of Pub/Sub's library. */
  publish(data: Uint8Array, attributes?: Record<string, string>, ...callback: unknown[]): Promise<string> {
    return this.publishMessage({ data, attributes }, ...callback);
  }

  /** The older call of Pub/Sub's library. */
  publishJSON(json: object, attributes?: Record<string, string>, ...callback: unknown[]): Promise<string> {
    return this.publishMessage({ json, attributes }, ...callback);
  }
}

/** Publishes as the function or the pod that it runs in. What Pub/Sub's own takes, such as projectId, makes no difference. */
export class PubSub {
  #post: Post;

  constructor(options: DataAPIOptions & { [option: string]: unknown } = {}) {
    this.#post = dataAPI("PubSub", options);
  }

  /** The topic of this name, or of projects/{project}/topics/{name}. Messages go out at once, whatever options says of batches. */
  topic(name: string, _options?: object): Topic {
    return new Topic(name.replace(/^projects\/[^/]+\/topics\//, ""), this.#post);
  }
}
