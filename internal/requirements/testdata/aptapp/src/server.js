const { execFile } = require("child_process");
const express = require("express");

execFile("magick", ["convert", "a.png", "b.webp"], () => {});
execFile("./bin/helper", [], () => {});
execFile("express", [], () => {});
