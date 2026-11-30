import { banner } from "./index.mjs";

const text = process.argv.slice(2).join(" ") || "nixpm";
console.log(banner(text, { color: false }));
