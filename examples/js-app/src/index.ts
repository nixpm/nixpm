import { object, string, number } from "@nixpm/validate";
import { banner } from "cli-banner";
import { colorLibVersion as logfmtColorVer, formatRecord } from "logfmt";
import { colorLibVersion as tableColorVer, renderTable } from "pretty-table";

const ServiceSchema = object({
  name: string({ minLength: 2 }),
  replicas: number({ min: 1, max: 64 }),
});

const svc = ServiceSchema.parse({ name: "nixpm-gateway", replicas: 3 });

console.log(banner("JS/TS + nixpm (Zero npm)"));
console.log(
  formatRecord("info", {
    service: svc.name,
    replicas: svc.replicas,
    logfmt_ansi: logfmtColorVer(),
    table_ansi: tableColorVer(),
  })
);
console.log(
  renderTable(
    ["Package", "Resolved ansi-colors", "Source"],
    [
      ["logfmt", logfmtColorVer(), "/nix/store (v1 isolated)"],
      ["pretty-table", tableColorVer(), "/nix/store (v2 isolated)"],
    ]
  )
);

if (logfmtColorVer() !== "1.2.0" || tableColorVer() !== "2.0.0") {
  throw new Error("Diamond dependency isolation check failed!");
}
