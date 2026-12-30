// hls.js/light is hls.js without features that the live view does not use, such as subtitles and
// separate audio tracks. The package has no types for it.
declare module "hls.js/light" {
  export { default } from "hls.js";
}
