// The memory and the voter ID for pages: they draw again when another tab votes or forgets everything.
import { useSyncExternalStore } from "react";
import { onChange, remember, type Memory } from "./memory.ts";
import { getVoterID } from "./voter.ts";

export const useMemory = (): Memory => useSyncExternalStore(onChange, remember, remember);
export const useVoterID = (): string => useSyncExternalStore(onChange, getVoterID, getVoterID);
