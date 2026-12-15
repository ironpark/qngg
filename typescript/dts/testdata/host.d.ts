declare const decode: (arg0: ArrayBuffer | ArrayBufferView | number[], arg1: number | bigint, arg2: bigint | null) => [
  ArrayBuffer | null,
  number,
  bigint,
  Date
];
interface Qngg1_userInput {
  "display-name"?: string;
  Next?: Qngg1_userInput | null;
  id?: number | bigint;
}
interface Qngg2_user {
  Hello: (arg0: string) => string;
  "display-name": string;
  Next: Qngg2_user | null;
  id?: number;
}
declare const findUser: (arg0: Qngg1_userInput, ...arg1: (number | bigint)[]) => [
  Qngg2_user | null,
  boolean
];
declare const noop: () => void;
declare const rawData: number[] | null;
declare const report: (arg0: string) => void;
declare const saveUser: (arg0: Qngg1_userInput | null) => Promise<void>;
interface Qngg3_page {
  Items: (Qngg2_user | null)[] | null;
  Index: Record<string, Qngg2_user | null> | null;
}
declare module "host:users" {
  export const list: (arg0: string) => Promise<Qngg3_page>;
  export const version: string;
  const __exports: {
    list: typeof list;
    version: typeof version;
  };
  export default __exports;
}
