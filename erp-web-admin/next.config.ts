import type { NextConfig } from "next";

// Development only: let the dev server answer pages opened from other
// devices on the LAN (a tablet or phone at http://10.x.x.x:3000) — Next.js
// blocks cross-origin requests to its dev resources (HMR, fonts) unless the
// host is listed. Private-network ranges by default; add more with
// NEXT_DEV_ALLOWED_ORIGINS (comma-separated hosts or wildcards). Has no
// effect on a production build.
const allowedDevOrigins = [
  "10.*.*.*",
  "192.168.*.*",
  ...Array.from({ length: 16 }, (_, i) => `172.${16 + i}.*.*`),
  ...(process.env.NEXT_DEV_ALLOWED_ORIGINS ?? "")
    .split(",")
    .map((s) => s.trim())
    .filter(Boolean),
];

// installer/build-package.ps1 builds the installed copy with
// ERP_PACKAGE=1: a self-contained server (output "standalone", run with a
// bundled node.exe) in its own folder, so it never touches the .next a
// developer's `next dev` or `next build` is using. Unset: as before.
const packaging = process.env.ERP_PACKAGE === "1";

const nextConfig: NextConfig = {
  allowedDevOrigins,
  ...(packaging ? { output: "standalone" as const, distDir: ".next-package", outputFileTracingRoot: __dirname } : {}),
};

export default nextConfig;
