import { api } from "../api/client";
import { forget, setData } from "../api/store";

export function signOut(): void {
  void api.logout().finally(() => {
    void api.session().then((s) => {
      setData("session", s);
      forget("", ["session"]);
    });
  });
}
