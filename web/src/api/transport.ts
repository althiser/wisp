// The only place that touches the network. The mock (dev only) swaps this
// object out; everything above it is identical for mock and real backend.

export interface EventSourceLike {
  readonly readyState: number;
  onopen: ((ev: Event) => void) | null;
  onerror: ((ev: Event) => void) | null;
  addEventListener(type: string, listener: (ev: MessageEvent<string>) => void): void;
  close(): void;
}

export interface Transport {
  fetch(url: string, init: RequestInit): Promise<Response>;
  events(url: string): EventSourceLike;
  /** Saves a GET endpoint's response as a file. */
  download(url: string): void;
}

export const browserTransport: Transport = {
  fetch: (url, init) => window.fetch(url, { credentials: "same-origin", ...init }),
  events: (url) => new EventSource(url) as unknown as EventSourceLike,
  download: (url) => {
    // The server sends Content-Disposition, so a plain navigation streams
    // straight to disk without loading the file into memory.
    const a = document.createElement("a");
    a.href = url;
    a.rel = "noopener";
    document.body.appendChild(a);
    a.click();
    a.remove();
  },
};

let current: Transport = browserTransport;

export function transport(): Transport {
  return current;
}

export function setTransport(t: Transport): void {
  current = t;
}
