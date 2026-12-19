import { api } from "../api/client";
import { forget, setData } from "../api/store";
import type { Session } from "../api/types";

export async function signOut(): Promise<void> {
  await api.logout();
  setData<Session>("session", (s) => s && { ...s, authenticated: false });
  forget("", ["session"]);
}
