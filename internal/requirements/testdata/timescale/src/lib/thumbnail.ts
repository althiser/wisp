import { spawn } from "node:child_process";

export function thumbnail(input: string, output: string) {
  // Pull one frame with ffmpeg.
  return spawn("ffmpeg", ["-i", input, "-frames:v", "1", output]);
}

const re = /x/;
re.exec("not a program");
