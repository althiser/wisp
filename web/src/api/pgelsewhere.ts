// Databases from elsewhere types (SPEC section 24).

import type { Database } from "./types";

export interface ExtensionStatus {
  name: string;
  status: "ready" | "pack_available" | "missing";
  packId?: string;
  packName?: string;
  preload?: boolean;
  restartNeeded?: boolean;
  license?: { name: string; url: string; summary: string };
  message?: string;
}

export interface RemoteInspect {
  host: string;
  port: number;
  database: string;
  maskedUrl: string;
  serverVersion: string;
  serverMajor: number;
  sizeBytes: number;
  targetMajor: number;
  extensions: ExtensionStatus[];
  dockerOnly?: boolean;
  message?: string;
}

export interface FileInspect {
  path: string;
  format: "custom" | "tar" | "directory" | "plain";
  sizeBytes: number;
  sourceVersion: string;
  sourceMajor: number;
  targetMajor: number;
  objectCount: number;
  extensions: ExtensionStatus[];
}

export interface CopyRemoteRequest {
  remoteUrl?: string;
  siteName?: string;
  envKey?: string;
  databaseName?: string;
  targetMajor?: number;
  confirmRestart?: boolean;
}

export interface RestoreFileRequest {
  path: string;
  mode?: "new" | "replace";
  databaseName?: string;
  siteName?: string;
  envKey?: string;
  targetMajor?: number;
  confirmRestart?: boolean;
}

export interface ElsewhereResult {
  database: Database | null;
  server: number;
  url?: string;
  safetyBackup?: string;
  previousAddress?: string;
  site?: string;
}

export interface UploadedDump {
  path: string;
  name: string;
  sizeBytes: number;
}

export interface PreviousAddress {
  hasPrevious: boolean;
  envKey?: string;
  maskedUrl?: string;
  savedAt?: string;
}
