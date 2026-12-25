/**
 * Dorothy Desktop Workbench — Version-Pinned Tailwind CSS v3 Configuration
 *
 * Canonical theme tokens mirrored from ./DESIGN.md.
 * Precompiled CSS: ./workbench.css
 * Toolchain: tailwindcss@3.4.17, @tailwindcss/forms@0.5.9, @tailwindcss/container-queries@0.1.1
 *
 * Rebuild from docs/design/desktop-workbench/:
 *   tailwindcss -c ./tailwind.config.js -i <(printf '@tailwind base;\n@tailwind components;\n@tailwind utilities;\n') -o ./workbench.css --minify
 */

const dorothyTheme = {
  extend: {
    colors: {
      "rose-berry": "#A83862",
      "sakura-plum": "#E58AAA",
      light: {
        canvas: "#FAF7F4",
        surface: "#FFFFFF",
        "surface-alt": "#F3ECE7",
        "user-bubble": "#F5E5EB",
        "on-user-bubble": "#2B2127",
        line: "#E6DCE0",
        "control-border": "#8F7D87",
        "switch-off": "#8F7D87",
        "on-surface": "#2B2127",
        "on-surface-muted": "#5D4E57",
        "on-surface-subtle": "#74636E",
        primary: "#A83862",
        "on-primary": "#FFFFFF",
        "soft-accent": "#F7EAEF",
        "on-soft-accent": "#851B47",
        success: "#2F7D4F",
        "on-success": "#FFFFFF",
        "success-soft": "#E9F5EE",
        warning: "#9A5B13",
        "warning-soft": "#FEF6E7",
        "warning-banner": "#FEF9EE",
        "warning-line": "#F2D9A6",
        danger: "#B42318",
        "on-danger": "#FFFFFF",
        "danger-soft": "#FDECEC",
      },
      dark: {
        canvas: "#161317",
        surface: "#1F1A20",
        "surface-alt": "#282129",
        "user-bubble": "#372433",
        "on-user-bubble": "#F1E9ED",
        line: "#312832",
        "control-border": "#827385",
        "switch-off": "#827385",
        "on-surface": "#F1E9ED",
        "on-surface-muted": "#C2B3BC",
        "on-surface-subtle": "#AB99A5",
        primary: "#E58AAA",
        "on-primary": "#3F001C",
        "soft-accent": "#2D1F28",
        "on-soft-accent": "#FFB1C6",
        success: "#5CB883",
        "on-success": "#002105",
        "success-soft": "#182A20",
        warning: "#F0B96B",
        "warning-soft": "#2D2314",
        "warning-banner": "#261E12",
        "warning-line": "#594221",
        danger: "#E5776B",
        "on-danger": "#410002",
        "danger-soft": "#311B1D",
      },
    },
    fontFamily: {
      display: ['"Crimson Pro"', "Georgia", '"Noto Serif SC"', "serif"],
      headline: ['"Noto Sans SC"', '"PingFang SC"', '"Microsoft YaHei"', "system-ui", "sans-serif"],
      title: ['"Noto Sans SC"', '"PingFang SC"', '"Microsoft YaHei"', "system-ui", "sans-serif"],
      body: ['"Noto Sans SC"', '"PingFang SC"', '"Microsoft YaHei"', "system-ui", "sans-serif"],
      label: ['"Noto Sans SC"', '"PingFang SC"', '"Microsoft YaHei"', "system-ui", "sans-serif"],
      mono: ['"Source Code Pro"', '"Cascadia Mono"', "Consolas", "monospace"],
    },
    fontSize: {
      "display-lg": ["36px", { lineHeight: "42px", letterSpacing: "-0.4px", fontWeight: "600" }],
      "display-lg-mobile": ["28px", { lineHeight: "34px", letterSpacing: "-0.2px", fontWeight: "600" }],
      "headline-md": ["18px", { lineHeight: "24px", letterSpacing: "-0.2px", fontWeight: "600" }],
      "title-sm": ["14px", { lineHeight: "20px", letterSpacing: "0px", fontWeight: "600" }],
      "body-md": ["14px", { lineHeight: "22px", letterSpacing: "0px", fontWeight: "400" }],
      "body-sm": ["13px", { lineHeight: "19px", letterSpacing: "0px", fontWeight: "400" }],
      "label-md": ["12px", { lineHeight: "16px", letterSpacing: "0px", fontWeight: "500" }],
      "label-sm": ["12px", { lineHeight: "14px", letterSpacing: "0.2px", fontWeight: "500" }],
      "mono-sm": ["12px", { lineHeight: "18px", letterSpacing: "0px", fontWeight: "400" }],
    },
    spacing: {
      xs: "4px",
      sm: "8px",
      md: "12px",
      lg: "16px",
      xl: "20px",
      "2xl": "24px",
      "3xl": "32px",
    },
    borderRadius: {
      sm: "6px",
      DEFAULT: "8px",
      md: "12px",
      lg: "16px",
      full: "9999px",
    },
    transitionDuration: {
      state: "120ms",
      surface: "200ms",
    },
    transitionTimingFunction: {
      surface: "cubic-bezier(0.2, 0, 0, 1)",
    },
  },
};

if (typeof module !== "undefined" && module.exports) {
  const path = require("path");
  const plugin = require("tailwindcss/plugin");
  module.exports = {
    content: [
      path.join(__dirname, "screens", "*.html"),
      path.join(__dirname, "workbench-a11y.js"),
    ],
    theme: dorothyTheme,
    plugins: [
      require("@tailwindcss/forms"),
      require("@tailwindcss/container-queries"),
      plugin(({ addBase, addComponents }) => {
        addComponents({
          ".wb-target-min": {
            minWidth: "24px",
            minHeight: "24px",
          },
          ".wb-pulse-limited": {
            animation: "wb-pulse 2s cubic-bezier(0.4, 0, 0.6, 1) 2",
          },
        });
        addBase({
          "@keyframes wb-pulse": {
            "50%": {
              opacity: "0.5",
            },
          },
          "@media (prefers-reduced-motion: reduce)": {
            ".animate-pulse, .wb-pulse-limited": {
              animation: "none !important",
            },
            "*, *::before, *::after": {
              animationDuration: "0.01ms !important",
              animationIterationCount: "1 !important",
              transitionDuration: "0.01ms !important",
              scrollBehavior: "auto !important",
            },
          },
        });
      }),
    ],
  };
} else if (typeof tailwind !== "undefined") {
  tailwind.config = { theme: dorothyTheme };
}
