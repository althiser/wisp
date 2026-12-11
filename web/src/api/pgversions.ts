import { api } from "./client";
import { invalidate, setData, useQuery } from "./store";
import type { PostgresServer, PostgresServers } from "./types";

/** Cache keys of the PostgreSQL versions part of Settings → Database (docs/api.md 10.5). */
export const pgKeys = {
  servers: "postgres-servers",
  databases: "postgres-databases",
  packs: "postgres-packs",
};

export const usePostgresServers = () => useQuery(pgKeys.servers, api.postgresServers);
export const usePostgresDatabases = () => useQuery(pgKeys.databases, api.postgresDatabases);
export const useExtensionPacks = () => useQuery(pgKeys.packs, () => api.extensionPacks());

/**
 * Merges one server's status (a response or a postgres_server event) into
 * the list. Events carry no measurements, so the last ones are kept.
 */
export function storePostgresServer(s: PostgresServer): void {
  setData<PostgresServers>(pgKeys.servers, (prev) => {
    if (!prev) return prev;
    const i = prev.servers.findIndex((x) => x.major === s.major);
    if (i < 0) {
      // A version just installed: it leaves the "available" list.
      return {
        servers: [...prev.servers, s].sort((a, b) => Number(b.default) - Number(a.default) || b.major - a.major),
        available: prev.available.filter((v) => v.major !== s.major),
      };
    }
    const old = prev.servers[i]!;
    const merged: PostgresServer = {
      ...old,
      ...s,
      diskBytes: s.diskBytes ?? old.diskBytes,
      memoryBytes: s.state === "running" ? (s.memoryBytes ?? old.memoryBytes) : null,
      connections: s.state === "running" ? (s.connections ?? old.connections) : null,
      databases: s.databases || old.databases,
      packs: s.packs.length ? s.packs : old.packs,
    };
    const servers = prev.servers.slice();
    servers[i] = merged;
    return { ...prev, servers };
  });
}

/** After a move, a pack install or a deletion: the lists are read again. */
export function refreshPostgresLists(): void {
  invalidate(pgKeys.servers);
  invalidate(pgKeys.databases);
}
