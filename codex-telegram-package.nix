{
  fetchurl,
  lib,
  python313,
}:
let
  python = python313;
  openai-codex = python.pkgs.buildPythonPackage rec {
    pname = "openai-codex";
    version = "0.1.0b2";
    format = "wheel";
    src = fetchurl {
      url = "https://files.pythonhosted.org/packages/b6/38/59e86bc20bdd4390faa979d2a0235d7be60ae895cd3ac6a92a49bfe080a7/openai_codex-0.1.0b2-py3-none-any.whl";
      hash = "sha256-nt8Iceng1uOVHNbDubGHZB5iR9lBNALfxmrDpfa6Zv8=";
    };
    dependencies = [ python.pkgs.pydantic ];
    dontCheckRuntimeDeps = true;
    pythonImportsCheck = [ "openai_codex" ];
  };
in
python.pkgs.buildPythonApplication {
  pname = "fritz-codex-telegram";
  version = "0.1.0";
  src = ./.;
  pyproject = true;

  build-system = [ python.pkgs.uv-build ];
  dependencies = [
    python.pkgs.httpx
    openai-codex
  ];
  nativeCheckInputs = [
    python.pkgs.pytest-asyncio
    python.pkgs.pytestCheckHook
  ];
  pythonImportsCheck = [ "fritz_gateway" ];

  meta = {
    description = "Telegram gateway backed by the OpenAI Codex Python SDK";
    mainProgram = "fritz-codex-telegram";
    platforms = lib.platforms.unix;
  };
}
