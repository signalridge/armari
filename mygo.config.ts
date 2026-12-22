import { defineConfig } from "mygo-cli";

export default defineConfig({
  name: "armari",
  identifier: "com.signalridge.armari",
  version: "0.3.0", // x-release-please-version
  icon: "resources/icon.png",
  resourcesExclude: ["icon/**"],
  urlSchemes: ["armari"],
  // `mygo dev` runs devCommand and loads devUrl; `mygo build` runs
  // buildCommand and embeds frontendDist into the app.
  devUrl: "http://localhost:5173",
  devCommand: "bun run dev:web",
  buildCommand: "bun run build:web",
  frontendDist: "dist",
  bindings: "src/mygo.ts",
  out: "build",
  i18n: { dir: "locales", source: "en" },
  macos: {
    minimumSystemVersion: "13.0",
    // Per-size .icns with optically simplified 16@2x and 32@2x glyphs (`make icons`).
    // Switch to "resources/icon/armari.icon" on Xcode 26+ for macOS 26 Assets.car.
    icon: "resources/icon/armari.icns",
  },
  // Phones: `mygo dev -platform ios` and `-platform android` run the app on a
  // simulator, an emulator or a device (`mygo devices` lists them, and
  // `mygo doctor` tells what is missing). What devices and stores need:
  // ios: { team: "ABCDE12345", infoPlist: { NSCameraUsageDescription: "Scan receipts." } },
  // android: { keystore: "upload.jks", keyAlias: "upload", permissions: ["CAMERA"] },
});
