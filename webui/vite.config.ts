/// <reference types="vitest" />
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join } from "node:path";
import { defineConfig, mergeConfig } from "vite";
import { defineConfig as defineTestConfig } from "vitest/config";
import { svelte } from '@sveltejs/vite-plugin-svelte'

const noticeFile = "THIRD_PARTY_NOTICES.txt";
const require = createRequire(import.meta.url);

// https://vitejs.dev/config/
const viteConfig = defineConfig({
    plugins: [
        svelte(),
        {
            name: "additional-bundle-licenses",
            generateBundle: {
                order: "post",
                handler(_, bundle) {
                    const notice = bundle[noticeFile];
                    if (notice?.type !== "asset" || typeof notice.source !== "string") {
                        throw new Error("Missing bundled license notices");
                    }
                    // Vite의 JavaScript 목록에는 Tailwind CSS와 가상 모듈인 preload 폴리필이 빠집니다.
                    const tailwindManifest = require.resolve("tailwindcss/package.json");
                    const tailwindLicense = readFileSync(join(dirname(tailwindManifest), "LICENSE"), "utf8");
                    const { version: tailwindVersion } = JSON.parse(readFileSync(tailwindManifest, "utf8"));
                    const viteManifest = require.resolve("vite/package.json");
                    const viteLicense = readFileSync(join(dirname(viteManifest), "LICENSE.md"), "utf8");
                    const { version: viteVersion } = JSON.parse(readFileSync(viteManifest, "utf8"));
                    notice.source += `\n\n## tailwindcss - ${tailwindVersion} (MIT)\n\n${tailwindLicense}`;
                    const viteCoreLicense = viteLicense.split("\n# Licenses of bundled dependencies")[0];
                    notice.source += `\n\n## Vite module preload polyfill - ${viteVersion} (MIT)\n\n${viteCoreLicense}`;
                },
            },
        },
    ],
    build: {
        outDir: 'dist',
        license: { fileName: noticeFile },
        emptyOutDir: true
    },
    server: {
        proxy: {
            '/drives': {
                target: 'http://localhost:3000',
                changeOrigin: true,
            },
            '/admin': {
                target: 'http://localhost:3000',
                changeOrigin: true,
            },
            '/config': {
                target: 'http://localhost:3000',
                changeOrigin: true,
            },
            '/routes': {
                target: 'http://localhost:3000',
                changeOrigin: true,
            },
            '/debug/vars': {
                target: 'http://localhost:3000',
                changeOrigin: true,
            },
            '/auth': {
                target: 'http://localhost:3000',
                changeOrigin: true,
                rewrite: (path: string) => path
            },
            '/vfs': {
                target: 'http://localhost:3000',
                changeOrigin: true,
                rewrite: (path: string) => path
            },
            '/sse': {
                target: 'http://localhost:3000',
                changeOrigin: true,
                rewrite: (path: string) => path
            }
        }
    },
    resolve: {
        conditions: ['browser']
    },
});

const testConfig = defineTestConfig({
    test: {
        globals: true,
        environment: 'jsdom',
        setupFiles: './src/setupTests.ts',
        include: ['src/**/*.{test,spec}.{js,ts}'],
    }
});

export default mergeConfig(viteConfig, testConfig);
