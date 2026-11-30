import { object, string } from "@nixpm/validate";
import { formatRecord } from "logfmt";

const Job = object({ id: string({ minLength: 1 }), lang: string() });
const j = Job.parse({ id: "poly-1", lang: "js" });
console.log(formatRecord("info", { component: "frontend", ...j }));
