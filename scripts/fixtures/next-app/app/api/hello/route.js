export const dynamic = 'force-dynamic';
export function GET() {
  return Response.json({ ok: true, pid: process.pid, node: process.version, user: process.env.USERNAME ?? null });
}
