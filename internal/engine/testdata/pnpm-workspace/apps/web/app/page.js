import fs from "node:fs";
import path from "node:path";
import { greet } from "@app/shared";

// Read on every request, relative to the working directory, which must be
// the app folder (apps/web), not the workspace top.
export const dynamic = "force-dynamic";

export default function Page() {
  const message = fs.readFileSync(path.join(process.cwd(), "content", "message.txt"), "utf8").trim();
  return (
    <main>
      <h1>{greet("workspace")}</h1>
      <p id="message">{message}</p>
    </main>
  );
}
