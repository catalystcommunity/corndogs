defmodule Corndogs.MixProject do
  use Mix.Project

  def project do
    [
      app: :corndogs,
      version: "0.0.0",
      elixir: "~> 1.14",
      deps: deps()
    ]
  end

  def application, do: [extra_applications: [:ssl]]

  defp deps do
    []
  end
end
